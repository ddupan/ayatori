// Package bearer 读取 bearer token（JWT）中不需要验证的信息。
package bearer

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// Expiry 读 JWT 的 exp，不验证签名：真正的验证在服务端。读不出来就当作已过期。
func Expiry(jwt string) time.Time {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}
