package wallet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shanshuiapi/shanshui-zifang/internal/chain"
)

// Only the bound route may resolve or dial the destination. A fresh TCP
// connection also makes route loss effective for the next request.
func routedClient(d chain.Dialer) (*http.Client, error) {
	if d == nil {
		return nil, errors.New("请先绑定链路")
	}
	t := &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	return &http.Client{Transport: t, Timeout: 18 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

var (
	errServiceOverloaded    = errors.New("服务繁忙，请稍后刷新（HTTP 529）")
	errAPIRateLimit         = errors.New("节点请求受限，请稍后重试")
	errAPIDailyLimit        = errors.New("节点每日额度已用尽，请等待额度重置或更换服务")
	errAPIUnavailable       = errors.New("节点暂时不可用，请稍后重试")
	errHistoryRangeTooLarge = errors.New("返回 HTTP 413")
)

// Retry-After may contain a delay in seconds or an HTTP date. A bad clock
// or an untrusted endpoint must not disable an endpoint indefinitely.
func retryAfterDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(seconds, 300)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return min(5*time.Minute, max(0, date.Sub(now)))
	}
	return 0
}

// TronGrid may return the same error under Error, error or message. Only
// retain the classification, never the echoed key, address or request.
func apiLimitCause(text string) error {
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "invalid key"), strings.Contains(text, "invalid api key"), strings.Contains(text, "unauthorized"), strings.Contains(text, "permission denied"):
		return nil
	case strings.Contains(text, "daily") && (strings.Contains(text, "exhaust") || strings.Contains(text, "exceed") || strings.Contains(text, "reached")):
		return errAPIDailyLimit
	case strings.Contains(text, "rate limit"), strings.Contains(text, "rate-limit"), strings.Contains(text, "too many requests"),
		strings.Contains(text, "frequency limit"), strings.Contains(text, "frequency is too high"), strings.Contains(text, "frequency of access"),
		strings.Contains(text, "temporarily blocked"), strings.Contains(text, "per-second credit limit"), strings.Contains(text, "exceeded the allowed rps"):
		return errAPIRateLimit
	}
	return nil
}

func limitEnvelope(raw []byte) error {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return apiLimitCause(string(raw))
	}
	var envelope struct {
		Error   json.RawMessage
		Message string
		Success *bool
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Success != nil && *envelope.Success {
		return nil
	}
	var description string
	if len(envelope.Error) > 0 && json.Unmarshal(envelope.Error, &description) != nil {
		var detail struct{ Message string }
		if json.Unmarshal(envelope.Error, &detail) == nil {
			description = detail.Message
		}
	}
	return apiLimitCause(description + " " + envelope.Message)
}

func (c node) responseError(req *http.Request, res *http.Response, limit error) error {
	status, host := res.StatusCode, req.URL.Hostname()
	if limit == nil && (status == http.StatusForbidden || status == http.StatusUnauthorized) {
		return c.accessDenied(req, status)
	}
	if status == http.StatusRequestEntityTooLarge {
		return fmt.Errorf("%s %w", host, errHistoryRangeTooLarge)
	}
	now := time.Now()
	delay := retryAfterDelay(res.Header.Get("Retry-After"), now)
	temporary := status == http.StatusRequestTimeout || status/100 == 5
	if status == http.StatusTooManyRequests && limit == nil {
		limit = errAPIRateLimit
	}
	if limit == errAPIDailyLimit && host == "api.trongrid.io" {
		// The account's daily allowance resets at 00:00 UTC.
		delay = now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
	} else if limit == errAPIDailyLimit && delay == 0 {
		delay = 30 * time.Second
	}
	var until time.Time
	var err error
	switch {
	case limit != nil:
		until = c.cooldown(req, delay, limit)
		err = fmt.Errorf("%s %w（HTTP %d）", host, limit, status)
		if limit != errAPIDailyLimit {
			err = nodeTransportError{error: err, throttled: true}
		}
	case status == 529:
		until = c.cooldown(req, delay, errServiceOverloaded)
		err = nodeTransportError{error: fmt.Errorf("%s %w", host, errServiceOverloaded), throttled: true}
	default:
		err = fmt.Errorf("%s 返回 HTTP %d", host, status)
		if !temporary {
			return err
		}
		err = nodeTransportError{error: err}
		if delay > 0 {
			until = c.cooldown(req, delay, errAPIUnavailable)
		} else {
			c.markRPCFailure(req)
		}
	}
	if !until.IsZero() {
		return apiRetryError{err, until}
	}
	return err
}

// A transport interruption can leave a broadcast's outcome unknown. Keep it
// distinct from a rejected transaction, wrong chain or mismatched receipt.
type nodeTransportError struct {
	error
	throttled bool
}

func (e nodeTransportError) Unwrap() error { return e.error }

func interruptedNodeRequest(err error) bool {
	var interrupted nodeTransportError
	return errors.As(err, &interrupted) && !errors.Is(err, context.Canceled)
}

type node struct {
	Network
	http *http.Client
}

func (c node) markRPCFailure(req *http.Request) {
	if (c.api.standby.id != "" || c.api.asBackup) && req.Context().Err() == nil {
		c.cooldown(req, 15*time.Second, errAPIUnavailable)
	}
}

func (c node) json(ctx context.Context, method, url string, body, out any) error {
	return c.read(ctx, method, url, body, func(r io.Reader) error {
		// Some RPCs return quota errors with HTTP 200. Restrict this
		// check to small envelopes, without buffering whole blocks or pages.
		if c.Tron || url == c.rpc {
			buffer := bufio.NewReaderSize(r, 4096)
			if raw, err := buffer.Peek(buffer.Size()); err == io.EOF && (bytes.Contains(raw, []byte(`"error"`)) ||
				bytes.Contains(raw, []byte(`"Error"`)) || bytes.Contains(raw, []byte(`"message"`))) {
				if limit := limitEnvelope(raw); limit != nil {
					return limit
				}
			}
			r = buffer
		}
		return json.NewDecoder(r).Decode(out)
	})
}
func (c node) read(ctx context.Context, method, url string, body any, decode func(io.Reader) error) error {
	if c.http == nil {
		return errors.New("链路尚未连接")
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return errors.New("节点请求地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	c.authorizeAPI(req)
	priority := requestPriority(ctx)
	if priority <= priorityPayment && c.requests != nil && req.URL.Scheme == "https" {
		defer c.protectPayment(req)()
	}
	methodID := apiMethodID(req, body)
	if priority >= priorityMonitor {
		if denied := c.usage.denied(methodID); denied != nil {
			return denied
		}
	}
	if err := c.awaitRequest(req); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nodeTransportError{error: err}
		}
		return err
	}
	// Recheck the original grant after any queue wait, immediately before I/O.
	if epoch, ok := ctx.Value(broadcastEpochKey{}).(uint64); ok && epoch != paymentEpoch.Load() {
		return errPaymentInvalidated
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.usage.record(priority, methodID, 0, nil)
		if ctx.Err() != nil {
			return nodeTransportError{error: ctx.Err()}
		}
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		c.markRPCFailure(req)
		if errors.Is(err, context.DeadlineExceeded) {
			return nodeTransportError{error: context.DeadlineExceeded}
		}
		return nodeTransportError{error: fmt.Errorf("通过链路访问 %s 失败", req.URL.Hostname())}
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		var cause error
		// PublicNode also uses TronGrid for address history. Match the actual
		// destination, not the provider selected for account reads.
		host := req.URL.Hostname()
		if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusForbidden && (host == "api.trongrid.io" || host == "nile.trongrid.io") {
			if raw, err := io.ReadAll(io.LimitReader(res.Body, 8192)); err == nil {
				cause = limitEnvelope(raw)
			}
		}
		err := c.responseError(req, res, cause)
		c.usage.record(priority, methodID, res.StatusCode, err)
		return err
	}
	c.usage.record(priority, methodID, res.StatusCode, nil)
	if err = decode(io.LimitReader(res.Body, 4<<20)); err != nil {
		if errors.Is(err, errAPIRateLimit) {
			return c.responseError(req, res, errAPIRateLimit)
		}
		if errors.Is(err, errAPIDailyLimit) {
			return c.responseError(req, res, errAPIDailyLimit)
		}
		if interruptedNodeRequest(err) {
			c.markRPCFailure(req)
			return err
		}
		invalid := errors.New("节点返回了无效数据")
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
			c.markRPCFailure(req)
			return nodeTransportError{error: invalid}
		}
		return invalid
	}
	return nil
}
func (c node) rpcCall(ctx context.Context, method string, params []any, out any) error {
	url := c.rpc
	if c.api.jsonRPC != "" {
		url = c.api.jsonRPC
	} else if c.Tron {
		url += "/jsonrpc"
	}
	var reply struct {
		Result json.RawMessage
		Error  *struct {
			Code    int
			Message string
		}
	}
	if err := c.json(ctx, "POST", url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, &reply); err != nil {
		return err
	}
	if reply.Error != nil {
		err := fmt.Errorf("节点拒绝 %s（%d）", method, reply.Error.Code)
		if method == "eth_getLogs" && isLogRangeLimit(reply.Error.Message) {
			return fmt.Errorf("%w：%w", err, errLogRangeLimit)
		}
		if method == "eth_getBlockByNumber" && isPrunedBlockMessage(reply.Error.Message) {
			return archiveUnavailable{err}
		}
		return err
	}
	if len(reply.Result) == 0 {
		return errors.New("节点未返回结果")
	}
	return json.Unmarshal(reply.Result, out)
}
func (c node) post(ctx context.Context, path string, body, out any) error {
	var raw json.RawMessage
	base := c.rpc
	if c.api.solidity != "" && strings.HasPrefix(path, "/walletsolidity/") {
		base = c.api.solidity
	}
	if err := c.json(ctx, "POST", base+path, body, &raw); err != nil {
		return err
	}
	var status struct{ Error string }
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &status) != nil || status.Error != "" {
		return errors.New("TRON 节点未返回有效结果")
	}
	return json.Unmarshal(raw, out)
}
