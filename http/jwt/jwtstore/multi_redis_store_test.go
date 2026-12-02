package jwtstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomooth/pkg/http/jwt"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultiRedisStore_SaveExpiredToken(t *testing.T) {
	client := newTestRedisClient(t)
	store := NewMultiRedisStore(client)

	// token already expired
	expiredTs := time.Now().Add(-1 * time.Hour).Unix()
	err := store.Save(context.Background(), _userID, "expired-token", expiredTs)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "already expired")
}

func TestMultiRedisStore_SaveWithNilClient(t *testing.T) {
	store := NewMultiRedisStore(nil)

	err := store.Save(context.Background(), _userID, "token", time.Now().Add(time.Hour).Unix())
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "redis client is nil")
}

func TestMultiRedisStore_CheckWithNilClient(t *testing.T) {
	store := NewMultiRedisStore(nil)

	err := store.Check(context.Background(), _userID, "token")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "redis client is nil")
}

func TestMultiRedisStore_RemoveWithNilClient(t *testing.T) {
	store := NewMultiRedisStore(nil)

	err := store.Remove(context.Background(), _userID, "token")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "redis client is nil")
}

func TestMultiRedisStore_CleanWithNilClient(t *testing.T) {
	store := NewMultiRedisStore(nil)

	err := store.Clean(context.Background(), _userID)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "redis client is nil")
}

func TestMultiRedisStore_CheckRedisError(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)

	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 2})
	store := NewMultiRedisStore(client)

	// Save a token first
	ts := time.Now().Add(10 * time.Minute).Unix()
	err = store.Save(context.Background(), _userID, "test-token", ts)
	assert.Nil(t, err)

	// Close redis to cause errors on subsequent calls
	mr.Close()

	err = store.Check(context.Background(), _userID, "test-token")
	assert.NotNil(t, err)
}

func TestMultiRedisStore_RemoveError(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)

	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 2})
	store := NewMultiRedisStore(client)

	// Close redis to cause errors
	mr.Close()

	err = store.Remove(context.Background(), _userID, "test-token")
	assert.NotNil(t, err)
}

func TestMultiRedisStore_CleanError(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)

	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 2})
	store := NewMultiRedisStore(client)

	// Close redis to cause errors
	mr.Close()

	err = store.Clean(context.Background(), _userID)
	assert.NotNil(t, err)
}

func TestMultiRedisStore(t *testing.T) {
	client := newTestRedisClient(t)
	store := NewMultiRedisStore(client)

	// 多次登录
	for i, token := range _tokens {
		ts := time.Now().Add(time.Minute * time.Duration((i+1)*10)).Unix()

		assert.Equal(t, token, _tokens[i])

		err := store.Save(context.Background(), _userID, token, ts)
		assert.Nil(t, err)
	}

	// 判断 token
	for _, token := range _tokens {
		err := store.Check(context.Background(), _userID, token)
		assert.Nil(t, err)
	}

	err := store.Check(context.Background(), _userID, "not-in-tokens")
	assert.NotNil(t, err)

	// 删除 token
	err = store.Remove(context.Background(), _userID, "not-in-tokens")
	assert.Nil(t, err)

	err = store.Remove(context.Background(), _userID, _tokens[len(_tokens)-1])
	assert.Nil(t, err)

	// 清理 token
	err = store.Clean(context.Background(), _userID)
	assert.Nil(t, err)
}

func TestMultiRedisStore_TouchSlidingWindow(t *testing.T) {
	mr := miniredis.NewMiniRedis()
	require.NoError(t, mr.Start())
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 2})
	store := NewMultiRedisStore(client)
	ctx := context.Background()
	key := fmt.Sprintf("jwt:multi:%d", _userID)

	require.Nil(t, store.Save(ctx, _userID, "touch-token", time.Now().Add(30*time.Second).Unix()))

	// 虚拟钟推进 10s：未顺延则 key 仅剩 20s 寿命
	mr.FastForward(10 * time.Second)
	require.Nil(t, store.Touch(ctx, _userID, "touch-token", 30*time.Second))

	// TTL 回满 idle 窗口（滑动顺延的直接信号）
	ttl := client.TTL(ctx, key).Val()
	assert.InDelta(t, 30.0, ttl.Seconds(), 2, "Touch 后 key TTL 应回满 idle 窗口")

	// 行为断言：累计推进 39s（超未顺延寿命 30s、未超顺延寿命 10+30=40s）——key 应存活
	mr.FastForward(29 * time.Second)
	exists, err := client.Exists(ctx, key).Result()
	require.Nil(t, err)
	assert.Equal(t, int64(1), exists, "顺延后的会话应在原窗口 + idle 内存活")

	// 再推 2s（41s > 40s）：key 消亡、token 失效
	mr.FastForward(2 * time.Second)
	err = store.Check(ctx, _userID, "touch-token")
	assert.NotNil(t, err, "超过顺延窗口后会话应失效")
}

func TestMultiRedisStore_TouchUnknownMemberNoOp(t *testing.T) {
	client := newTestRedisClient(t)
	store := NewMultiRedisStore(client)
	ctx := context.Background()
	key := fmt.Sprintf("jwt:multi:%d", _userID)
	realHashed := jwt.DefaultHashFunc("real-token")

	require.Nil(t, store.Save(ctx, _userID, "real-token", time.Now().Add(30*time.Second).Unix()))

	// 不存在的 member：静默跳过（不报错、不动他人）
	require.Nil(t, store.Touch(ctx, _userID, "ghost-token", 30*time.Second))

	score, err := client.ZScore(ctx, key, realHashed).Result()
	require.Nil(t, err)
	assert.InDelta(t, time.Now().Add(30*time.Second).Unix(), int64(score), 3, "无效 Touch 不应影响既有 token 的 score")
}

// TestMultiRedisStore_IdlePerToken 终审 C1 守护：兄弟 token 活跃不得保活已闲置的 token
// ——score 是 per-token 空闲窗口记录，Check 必须感知（key TTL 只是清扫底座，不是判据）。
// 数据构造形态（score 直接表达「活跃/闲置」），绕开 miniredis 虚拟钟与脚本真实钟的域差。
func TestMultiRedisStore_IdlePerToken(t *testing.T) {
	client := newTestRedisClient(t)
	store := NewMultiRedisStore(client)
	ctx := context.Background()
	key := fmt.Sprintf("jwt:multi:%d", _userID)
	hashA := jwt.DefaultHashFunc("token-A")
	hashB := jwt.DefaultHashFunc("token-B")
	now := time.Now().Unix()

	// A 活跃（score 在未来）；B 已闲置超窗（score 在过去）
	require.Nil(t, client.ZAdd(ctx, key, redis.Z{Score: float64(now + 30), Member: hashA}).Err())
	require.Nil(t, client.ZAdd(ctx, key, redis.Z{Score: float64(now - 10), Member: hashB}).Err())
	// key TTL 被（兄弟 token 的活跃）大幅保活——不构成对 B 的豁免
	require.Nil(t, client.Expire(ctx, key, 300*time.Second).Err())

	assert.Nil(t, store.Check(ctx, _userID, "token-A"), "活跃 token 应有效")
	assert.NotNil(t, store.Check(ctx, _userID, "token-B"), "闲置超窗 token 必须被拒绝（key TTL 被兄弟 token 保活不构成豁免）")

	// 超窗 member 应被就地除名（僵尸不再撑 key）
	_, err := client.ZScore(ctx, key, hashB).Result()
	assert.True(t, errors.Is(err, redis.Nil), "超窗 member 应被就地除名，err=%v", err)
}

func TestMultiRedisStore_KeyPrefix(t *testing.T) {
	client := newTestRedisClient(t)
	store := NewMultiRedisStore(client, WithMultiKeyPrefix("jwt:refresh:"))

	require.Nil(t, store.Save(context.Background(), _userID, "tk", time.Now().Add(time.Hour).Unix()))
	assert.Equal(t, int64(1), client.Exists(context.Background(), fmt.Sprintf("jwt:refresh:%d", _userID)).Val())
	assert.Equal(t, int64(0), client.Exists(context.Background(), fmt.Sprintf("jwt:multi:%d", _userID)).Val())
}
