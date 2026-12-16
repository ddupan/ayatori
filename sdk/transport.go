package sdk

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// backoffBase、backoffCap：第 n 次重试前随机等待 [0, min(backoffCap, backoffBase*2^n))（full jitter）。
	backoffBase = 500 * time.Millisecond
	backoffCap  = 10 * time.Second
	// maxRetryAfter：服务端要求等待更久时不重试，把响应交给调用方。
	maxRetryAfter = 30 * time.Second
)

// transport 写入 User-Agent，在 token 被拒绝时换一次 token 重发，并重试暂时性的失败。
type transport struct {
	base      http.RoundTripper
	tokens    *tokenCache
	userAgent string
	attempts  int
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	req = req.Clone(ctx)
	req.Header.Set("User-Agent", t.userAgent)
	reauthenticated := false
	for attempt := 1; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusUnauthorized && !reauthenticated && replayable(req) {
			reauthenticated, attempt = true, attempt-1
			token, err := t.tokens.get(ctx, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
			if err != nil {
				discard(resp)
				return nil, err
			}
			if req, err = rewind(req); err != nil {
				discard(resp)
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			discard(resp)
			continue
		}
		delay, retry := retryable(req, resp, err)
		if !retry || attempt >= t.attempts || !replayable(req) {
			return resp, err
		}
		if delay < 0 {
			delay = rand.N(min(backoffCap, backoffBase<<attempt)) //nolint:gosec // 退避抖动不需要密码学随机数
		}
		if resp != nil {
			discard(resp)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if req, err = rewind(req); err != nil {
			return nil, err
		}
	}
}

// retryable 判断是否重试；delay 为负时按退避等待，否则是服务端 Retry-After 要求的时间。
func retryable(req *http.Request, resp *http.Response, err error) (delay time.Duration, retry bool) {
	if err != nil {
		var unknownAuthority x509.UnknownAuthorityError
		var verification *tls.CertificateVerificationError
		if req.Context().Err() != nil || errors.As(err, &unknownAuthority) || errors.As(err, &verification) {
			return 0, false
		}
		return -1, idempotent(req.Method)
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		// 429 表示请求没有被处理，任何方法都可以重发。
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if !idempotent(req.Method) {
			return 0, false
		}
	default:
		return 0, false
	}
	return retryAfter(resp.Header.Get("Retry-After"))
}

// retryAfter 解析秒数或 HTTP 日期（RFC 9110 10.2.3）；没有或无法解析时按退避等待。
func retryAfter(value string) (time.Duration, bool) {
	if value == "" {
		return -1, true
	}
	var delay time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		delay = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		delay = time.Until(at)
	} else {
		return -1, true
	}
	return max(delay, 0), delay <= maxRetryAfter
}

func idempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// replayable：请求体可以重新读取。
func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func rewind(req *http.Request) (*http.Request, error) {
	next := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		next.Body = body
	}
	return next, nil
}

// discard 读完并关闭响应体，连接可以复用。
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
}
