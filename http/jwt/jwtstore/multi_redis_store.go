package jwtstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gomooth/framework/xcode"
	"github.com/gomooth/pkg/http/jwt"
	"github.com/gomooth/xerror"

	"github.com/redis/go-redis/v9"
)

// luaSave 原子地清理过期 token、添加新 token、刷新 key TTL
// KEYS[1] = jwt:multi:{userID}
// ARGV[1] = score (expire timestamp)
// ARGV[2] = member (hashed token)
// ARGV[3] = ttl (seconds)
// ARGV[4] = now (unix timestamp, for cleanup threshold)
var luaSave = redis.NewScript(`
local key = KEYS[1]
local score = tonumber(ARGV[1])
local member = ARGV[2]
local ttl = tonumber(ARGV[3])
local now = tonumber(ARGV[4])
-- 清理过期 token
redis.call('ZREMRANGEBYSCORE', key, 0, now)
-- 添加新 token
redis.call('ZADD', key, score, member)
-- 刷新 key 的 TTL
redis.call('EXPIRE', key, ttl)
return 1
`)

type multiRedisStore struct {
	client    *redis.Client
	hashFunc  jwt.HashFunc
	keyPrefix string // 键前缀（默认 jwt:multi:；refresh 存储用 jwt:refresh: 隔离键空间）
}

var _ jwt.StatefulStore = (*multiRedisStore)(nil)

// NewMultiRedisStore 有状态 token 存储
func NewMultiRedisStore(client *redis.Client, opts ...func(*multiRedisStore)) jwt.StatefulStore {
	s := &multiRedisStore{
		client:    client,
		hashFunc:  jwt.DefaultHashFunc,
		keyPrefix: "jwt:multi:",
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// WithMultiHashFunc sets the hash function for token storage.
func WithMultiHashFunc(fn jwt.HashFunc) func(*multiRedisStore) {
	return func(s *multiRedisStore) {
		if fn != nil {
			s.hashFunc = fn
		}
	}
}

// WithMultiKeyPrefix 设置键前缀（默认 jwt:multi:）。refresh token 存储用
// 独立前缀（如 jwt:refresh:）与访问会话键空间隔离。
func WithMultiKeyPrefix(prefix string) func(*multiRedisStore) {
	return func(s *multiRedisStore) {
		if prefix != "" {
			s.keyPrefix = prefix
		}
	}
}

func (s *multiRedisStore) getKey(userID uint) string {
	return fmt.Sprintf("%s%d", s.keyPrefix, userID)
}

func (s *multiRedisStore) Save(ctx context.Context, userID uint, token string, expireTs int64) error {
	if s.client == nil {
		return xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwtstore: redis client is nil")
	}

	ttl := time.Until(time.Unix(expireTs, 0))
	if ttl <= 0 {
		// token 已过期，仅清理过期项
		key := s.getKey(userID)
		now := fmt.Sprintf("%d", time.Now().Unix())
		if err := s.client.ZRemRangeByScore(ctx, key, "0", now).Err(); err != nil {
			slog.Warn("jwtstore: clean expired tokens failed", slog.String("component", "jwtstore"), slog.Uint64("userID", uint64(userID)), slog.Any("error", err))
		}
		return xerror.NewXCode(xcode.ErrJWTTokenExpired, "jwtstore: token already expired before save")
	}

	key := s.getKey(userID)
	_, err := luaSave.Run(ctx, s.client, []string{key},
		expireTs,
		s.hashFunc(token),
		int(ttl.Seconds()),
		time.Now().Unix(),
	).Result()
	if err != nil {
		return err
	}

	return nil
}

// luaCheck 校验 token 空闲窗口：member 存在且 score（=该 token 的过期时间戳）未过
// —— score 是 per-token 判据，key TTL 只是 zset 清扫底座（兄弟 token 的活跃会刷新
// key TTL，但不构成对已闲置 token 的豁免）。窗口耗尽的 member 就地除名。
// KEYS[1] = jwt:multi:{userID}；ARGV[1] = hashed token；ARGV[2] = now
var luaCheck = redis.NewScript(`
local key = KEYS[1]
local member = ARGV[1]
local now = tonumber(ARGV[2])
local score = redis.call('ZSCORE', key, member)
if score == false then
	return 0
end
if tonumber(score) < now then
	redis.call('ZREM', key, member)
	return 0
end
return 1
`)

func (s *multiRedisStore) Check(ctx context.Context, userID uint, token string) error {
	if s.client == nil {
		return xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwtstore: redis client is nil")
	}

	key := s.getKey(userID)

	ok, err := luaCheck.Run(ctx, s.client, []string{key}, s.hashFunc(token), time.Now().Unix()).Bool()
	if err != nil {
		return err
	}
	if !ok {
		return xerror.NewXCode(xcode.ErrJWTTokenRevoked, "jwtstore: token not found or revoked")
	}
	return nil
}

// luaTouch 滑动续期：member 存在则更新 score 至 now+idle 并保底 key TTL
// KEYS[1] = jwt:multi:{userID}；ARGV[1] = hashed token；ARGV[2] = idle 秒数；ARGV[3] = now
// key TTL 取 max(idle, 现TTL)：多 token 并存时不缩短其他 token 的存活底座
var luaTouch = redis.NewScript(`
local key = KEYS[1]
local member = ARGV[1]
local idle = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local score = redis.call('ZSCORE', key, member)
if score == false then
	return 0
end
redis.call('ZADD', key, now + idle, member)
local cur = redis.call('TTL', key)
if cur < idle then
	redis.call('EXPIRE', key, idle)
end
return 1
`)

// Touch 滑动续期：token 有效则原子顺延其空闲窗口至 now+idle，无效静默跳过。
func (s *multiRedisStore) Touch(ctx context.Context, userID uint, token string, idle time.Duration) error {
	if s.client == nil {
		return xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwtstore: redis client is nil")
	}

	if idle <= 0 {
		return nil
	}
	if idle < time.Second {
		idle = time.Second // 亚秒取整归零会让 EXPIRE 0 直接删键（瞬时登出）
	}

	key := s.getKey(userID)
	_, err := luaTouch.Run(ctx, s.client, []string{key},
		s.hashFunc(token),
		int(idle.Seconds()),
		time.Now().Unix(),
	).Result()
	return err
}

func (s *multiRedisStore) Remove(ctx context.Context, userID uint, token string) error {
	if s.client == nil {
		return xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwtstore: redis client is nil")
	}

	key := s.getKey(userID)

	return s.client.ZRem(ctx, key, s.hashFunc(token)).Err()
}

func (s *multiRedisStore) Clean(ctx context.Context, userID uint) error {
	if s.client == nil {
		return xerror.NewXCode(xcode.ErrJWTTokenInvalid, "jwtstore: redis client is nil")
	}

	key := s.getKey(userID)

	return s.client.Del(ctx, key).Err()
}
