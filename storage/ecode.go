package storage

import (
	"net/http"

	xc "github.com/gomooth/xerror/xcode"
)

// 存储域错误码，号段 105xx（族平台 10 段内）。
var (
	// ErrStoragePathInvalid 存储路径无效。
	ErrStoragePathInvalid = xc.NewWithHTTPStatus(10501, http.StatusBadRequest, "存储路径无效")
)

func init() {
	xc.Register(ErrStoragePathInvalid)
}
