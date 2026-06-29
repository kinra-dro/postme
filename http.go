package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// envVarRE matches {{name}} placeholders.
var envVarRE = regexp.MustCompile(`\{\{([^}]+)\}\}`)

// substituteEnv replaces every {{name}} in s with env[name]; unresolved
// placeholders are left untouched.
func substituteEnv(s string, env map[string]string) string {
	if s == "" {
		return s
	}
	return envVarRE.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := env[m[2:len(m)-2]]; ok {
			return v
		}
		return m
	})
}

// defaultTimeout is applied when a request specifies no Timeout. It only
// bounds the request itself (via context); the connection pool and idle
// timeouts on Transport are independent.
const defaultTimeout = 30 * time.Second

// httpClient is the single, process-wide HTTP client. Its Transport pools
// connections; the whole program only sends requests so there is no reason
// to keep multiple clients. http.Client is concurrency-safe, so making it a
// package-level singleton is simpler than threading it through State.
//
// No client.Timeout: per-request timeout is enforced via context.WithTimeout
// inside doRequest, which lets users override it per call (e.g. --timeout 5m).
var httpClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

// doResult is the outcome of one request. The caller owns Response.Body
// and must close it.
type doResult struct {
	Response  *http.Response
	ElapsedMs float64
}

// doRequest sends one HTTP request built from req. env is used for
// {{var}} substitution.
//
// Behavioural details:
//   - Missing URL scheme is prefixed with https://.
//   - A user-supplied Content-Type wins; otherwise it is auto-set from
//     req.ContentType.
//   - req.Timeout (Go duration string) bounds the call; empty -> defaultTimeout.
//   - ctx controls cancellation so SIGINT can interrupt the call.
func doRequest(ctx context.Context, req Request, env map[string]string) (*doResult, error) {
	turl := substituteEnv(req.URL, env)
	if !strings.HasPrefix(turl, "http://") && !strings.HasPrefix(turl, "https://") {
		turl = "http://" + turl
	}

	timeout, err := resolveTimeout(req.Timeout)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if req.Body != "" {
		body = strings.NewReader(substituteEnv(req.Body, env))
	}

	httpReq, err := http.NewRequestWithContext(callCtx, req.Method, turl, body)
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		httpReq.Header.Set(k, substituteEnv(v, env))
	}
	if req.Body != "" && httpReq.Header.Get("Content-Type") == "" {
		switch req.ContentType {
		case "json":
			httpReq.Header.Set("Content-Type", "application/json")
		case "form":
			httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}

	start := time.Now()
	resp, err := httpClient.Do(httpReq)
	elapsed := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return &doResult{ElapsedMs: elapsed}, translateNetError(err, ctx, timeout, turl)
	}
	return &doResult{Response: resp, ElapsedMs: elapsed}, nil
}

// translateNetError converts net/http low-level errors into messages that
// describe what actually went wrong (timeout vs cancelled vs DNS vs refused
// vs TLS etc.) and which URL was affected. The original error is preserved
// via %w so callers can still errors.Is(..., context.DeadlineExceeded).
//
// parentCtx is the caller-supplied context (e.g. from SIGINT); we use it to
// tell apart "per-request timeout" from "user pressed Ctrl-C". timeout is
// the duration applied to this specific call, included in the message.
func translateNetError(err error, parentCtx context.Context, timeout time.Duration, fullURL string) error {
	host := hostFromURL(fullURL)

	// User cancellation (SIGINT) propagates as context.Canceled on the parent.
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return fmt.Errorf("请求被取消 (Ctrl-C): %w", err)
	}
	// Per-request deadline.
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("请求超时 (%s)，可用 -t 延长超时: %w", timeout, err)
	}

	// Connection refused: server reachable but not listening on that port.
	// On Windows the message is "No connection could be made because the target
	// machine actively refused it"; matching the substring covers both.
	msg := err.Error()
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused") {
		return fmt.Errorf("连接被拒绝: %s 端口未监听或服务未启动 (%w)", host, err)
	}
	// DNS failure.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("DNS 解析失败: 无法找到主机 %q (%w)", dnsErr.Name, err)
	}
	// TLS / certificate problems. crypto/tls errors don't expose a stable type
	// for all cases, so string-match the most common ones.
	if strings.Contains(msg, "x509:") || strings.Contains(msg, "tls:") ||
		strings.Contains(msg, "certificate") {
		return fmt.Errorf("TLS/证书错误 (%s): %w", host, err)
	}
	// Generic network unreachable / no route.
	if strings.Contains(msg, "no route to host") || strings.Contains(msg, "network is unreachable") {
		return fmt.Errorf("网络不可达: %s (%w)", host, err)
	}
	// Peer closed the connection unexpectedly.
	if errors.Is(err, io.EOF) || strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "connection reset") {
		return fmt.Errorf("连接被对方关闭: %s (%w)", host, err)
	}

	// Fall back to the original error untouched.
	return err
}

// hostFromURL extracts host:port for error messages. On parse failure it
// returns the input unchanged so the message still has *some* context.
func hostFromURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	return u.Host
}

// resolveTimeout parses the user-supplied duration string. Empty falls back
// to defaultTimeout; non-positive values are rejected (would never complete).
func resolveTimeout(s string) (time.Duration, error) {
	if s == "" {
		return defaultTimeout, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("超时格式错误: %q (例如 30s, 1m, 500ms)", s)
	}
	if d <= 0 {
		return 0, fmt.Errorf("超时必须大于 0: %q", s)
	}
	return d, nil
}

// maxResponseBytes caps the size of a single response read to avoid OOM.
const maxResponseBytes int64 = 10 * 1024 * 1024 // 10 MiB

// readBody reads at most maxResponseBytes from r.Body.
func readBody(r *http.Response) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, maxResponseBytes))
}
