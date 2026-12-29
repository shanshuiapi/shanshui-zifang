package wallet

import (
	"errors"
	"fmt"
	"hash/maphash"
	"net/http"
	"strings"
	"sync"
	"time"
)

// One instance per unlocked wallet, network and route. Unlike the quota
// scheduler these counters must never be shared between wallet sessions.
type apiUsage struct {
	mu      sync.Mutex
	counts  [4]APIUsage
	refused map[uint64]apiRetryError
}

type APIUsage struct {
	Kind                       string
	Requests, HTTP429, HTTP403 uint64
}

type apiDeniedError struct{ error }

type paymentReceiptKey struct{}

func (e apiDeniedError) Unwrap() error { return e.error }

func APIAccessDenied(err error) bool {
	var denied apiDeniedError
	return errors.Is(err, errAPIDailyLimit) || errors.As(err, &denied)
}

func (c node) accessDenied(req *http.Request, status int) error {
	host := req.URL.Hostname()
	err := fmt.Errorf("%s 返回 HTTP %d", host, status)
	if c.api.provider != "" || len(apiPresets(c.Network)) != 0 {
		err = fmt.Errorf("%s 拒绝访问（HTTP %d），请在钱包网络菜单的「API 节点」检查授权或更换服务", host, status)
	}
	return apiRetryError{apiDeniedError{archiveReadError(status, err)}, time.Now().Add(2 * time.Minute)}
}

// Only fixed operation names enter the refusal cache. GET paths may contain
// an address or transaction ID. Never retain the URL, account, body or key.
func apiMethodID(req *http.Request, body any) uint64 {
	method := req.Method
	if req.Method == http.MethodGet {
		for _, suffix := range []string{"/trc20", "/transactions", "/finalized-head", "/blocks", "/token-transfers"} {
			if strings.HasSuffix(req.URL.Path, suffix) {
				method = suffix
				break
			}
		}
	} else if data, ok := body.(map[string]any); ok && data["jsonrpc"] == "2.0" {
		method, _ = data["method"].(string)
		if params, ok := data["params"].([]any); ok && method == "eth_getBlockByNumber" && len(params) > 0 {
			tag, _ := params[0].(string)
			switch tag {
			case "latest", "finalized", "safe", "pending":
				method += "/" + tag
			}
		}
	} else if _, path, ok := strings.Cut(req.URL.Path, "/wallet"); ok {
		method = path
	}
	if req.Context().Value(paymentReceiptKey{}) != nil {
		method += "/payment"
	}
	return maphash.String(quotaSeed, req.URL.Host+"\x00"+method)
}

func (u *apiUsage) denied(method uint64) error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if previous, ok := u.refused[method]; ok && time.Now().Before(previous.until) {
		return previous
	}
	return nil
}

func (u *apiUsage) record(priority walletPriority, method uint64, status int, err error) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	// Signed broadcasts and their payment preparation belong in one row.
	row := &u.counts[max(priority, priorityPayment)-priorityPayment]
	row.Requests++
	switch status {
	case http.StatusTooManyRequests:
		row.HTTP429++
	case http.StatusForbidden:
		row.HTTP403++
	}
	var refusal apiRetryError
	var denied apiDeniedError
	if errors.As(err, &denied) && errors.As(err, &refusal) {
		if u.refused == nil {
			u.refused = make(map[uint64]apiRetryError)
		}
		u.refused[method] = refusal
	} else if status/100 == 2 {
		delete(u.refused, method)
	}
}

func (u *apiUsage) snapshot() []APIUsage {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	var result []APIUsage
	for i, kind := range [...]string{"payment", "interactive", "monitor", "archive"} {
		row := u.counts[i]
		if row.Requests != 0 {
			row.Kind = kind
			result = append(result, row)
		}
	}
	return result
}
