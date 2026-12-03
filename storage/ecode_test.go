package storage

import (
	"net/http"
	"testing"

	xc "github.com/gomooth/xerror/xcode"
)

// TestStorageEcodeCodes 锁定存储域错误码三元组（码值/HTTP 状态/文案）
func TestStorageEcodeCodes(t *testing.T) {
	if got := ErrStoragePathInvalid.Code(); got != 10501 {
		t.Errorf("ErrStoragePathInvalid.Code() = %d, want 10501", got)
	}
	if got := ErrStoragePathInvalid.HttpStatus(); got != http.StatusBadRequest {
		t.Errorf("ErrStoragePathInvalid.HttpStatus() = %d, want %d", got, http.StatusBadRequest)
	}
	if got := ErrStoragePathInvalid.String(); got != "存储路径无效" {
		t.Errorf("ErrStoragePathInvalid.String() = %q, want %q", got, "存储路径无效")
	}
}

// TestStorageEcodeRegistered 断言码已登记全局注册表（对已注册码再 Register 应 panic）
func TestStorageEcodeRegistered(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Errorf("code %d not registered: Register did not panic on duplicate", ErrStoragePathInvalid.Code())
			}
		}()
		xc.Register(ErrStoragePathInvalid)
	}()
}
