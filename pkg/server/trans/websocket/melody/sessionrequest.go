package melody

import (
	"errors"
	"time"
)

// SessionRequest 表示 WebSocket logon/login 请求载荷与会话认证快照。
type SessionRequest struct {
	ApiKey     string `json:"apiKey"`
	Signature  string `json:"signature"`
	Timestamp  int64  `json:"timestamp"`
	Nonce      string `json:"nonce,omitempty"`
	RecvWindow string `json:"recvWindow,omitempty"`
	Token      string `json:"token"`
	userID     string
	userName   string
}

// Response 构造 WebSocket 登录与状态查询响应。
// 仅在非 Bearer（HMAC）路径返回会话中的 ApiKey（经 logon 脱敏后的摘要），
// Bearer 路径始终返回空字符串，避免回显明文 Token 或未验证的附加 ApiKey。
func (own *SessionRequest) Response() *SessionResponse {
	key := ""
	if own != nil && own.Token == "" {
		key = own.ApiKey
	}
	now := time.Now().Unix()
	return &SessionResponse{
		ApiKey:           key,
		AuthorizedSince:  now,
		ConnectedSince:   now,
		ReturnRateLimits: false,
	}
}

// Validate 校验登录请求是否携带有效的 Bearer Token 或完整的 HMAC 鉴权字段。
func (own *SessionRequest) Validate() error {
	if own == nil {
		return errors.New("invalid session request")
	}
	if own.Token == "" && (own.ApiKey == "" || own.Signature == "" || own.Timestamp == 0 || own.Nonce == "") {
		return errors.New("invalid session request")
	}
	return nil
}

// SessionResponse 表示 WebSocket logon/login/status/logout 的标准响应结构。
type SessionResponse struct {
	ApiKey           string `json:"apiKey"`
	AuthorizedSince  int64  `json:"authorizedSince"`
	ConnectedSince   int64  `json:"connectedSince"`
	ReturnRateLimits bool   `json:"returnRateLimits"`
	ServerTime       int64  `json:"serverTime"`
}
