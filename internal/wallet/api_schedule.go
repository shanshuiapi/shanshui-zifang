package wallet

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type walletPriority int

const (
	priorityBroadcast walletPriority = iota
	priorityPayment
	priorityInteractive
	priorityMonitor
	priorityArchive
)

type priorityKey struct{}

func withWalletPriority(ctx context.Context, priority walletPriority) context.Context {
	return context.WithValue(ctx, priorityKey{}, priority)
}

func requestPriority(ctx context.Context) walletPriority {
	if priority, ok := ctx.Value(priorityKey{}).(walletPriority); ok {
		return priority
	}
	return priorityInteractive
}

// Share only quota timing. Nodes, credentials, responses and connections stay
// with the wallet and its bound route. Keys never enter the queue or a log.
type apiScheduler struct {
	mu      sync.Mutex
	lanes   map[quotaScope]*quotaLane
	pruneAt time.Time
}

type quotaScope struct {
	service  string
	identity uint64
	keyed    bool
}

type quotaCharge struct {
	at   time.Time
	cost int
}

type quotaLane struct {
	charges      []quotaCharge
	blockedUntil time.Time
	cause        error
	waiters      []*quotaWaiter
	paying       int
	backgroundAt time.Time
	recoverUntil time.Time
	backoff      time.Duration
}

type quotaWaiter struct {
	priority walletPriority
	wake     chan struct{}
}

var quotaSeed = maphash.MakeSeed()

func (n Network) requestQuota(req *http.Request) (quotaScope, int, int) {
	host := strings.ToLower(req.URL.Host)
	key := req.Header.Get("TRON-PRO-API-KEY")
	if key == "" {
		key = req.Header.Get("x-api-key")
	}
	scope := quotaScope{service: host, identity: n.quotaRoute}
	if key != "" {
		scope.keyed = true
		scope.identity = maphash.String(quotaSeed, key)
	} else if n.api.provider == customProvider {
		// A private RPC path can carry one subscription across routes. Bare
		// origins share the same anonymous budget as their built-in preset.
		url := req.URL.String()
		var endpoint string
		if n.Tron && n.indexer != "" && (url == n.indexer || req.Method == http.MethodGet && strings.HasPrefix(url, n.indexer+"/")) {
			endpoint = n.indexer
		} else if url == n.rpc || strings.HasPrefix(url, n.rpc+"/") {
			endpoint = n.rpc
		}
		if strings.TrimRight(endpoint, "/") != endpointOrigin(endpoint) {
			scope.identity = maphash.String(quotaSeed, endpoint)
		}
	}
	switch host {
	case "api.trongrid.io", "nile.trongrid.io":
		// Local pacing units, not a promise about a provider's plan. Leave
		// room for heavier index queries and signed transaction broadcasts.
		limit, cost := 300, 80
		if scope.keyed {
			limit = 500
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/transactions/trc20"):
			cost = 200
		case strings.HasSuffix(req.URL.Path, "/transactions"):
			cost = 160
		case req.URL.Path == "/wallet/broadcasthex":
			cost = 150
		}
		return scope, limit, cost
	case "tron-rpc.publicnode.com", "tron-solidity-rpc.publicnode.com", "tron-evm-rpc.publicnode.com":
		scope.service = "tron-rpc.publicnode.com"
		return scope, 8, 1
	case "api.tatum.io", "tron-mainnet.gateway.tatum.io", "ethereum-mainnet.gateway.tatum.io", "ethereum-sepolia.gateway.tatum.io", "polygon-mainnet.gateway.tatum.io":
		scope.service = "api.tatum.io"
		return scope, 3, 1
	default:
		return scope, 10, 1
	}
}

func (n Network) endpointCooldown(endpoint string) (time.Time, error) {
	if n.requests == nil || endpoint == "" {
		return time.Time{}, nil
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return time.Time{}, nil
	}
	n.authorizeAPI(req)
	scope, _, _ := n.requestQuota(req)
	n.requests.mu.Lock()
	defer n.requests.mu.Unlock()
	if lane := n.requests.lanes[scope]; lane != nil && time.Now().Before(lane.blockedUntil) {
		return lane.blockedUntil, lane.cause
	}
	return time.Time{}, nil
}

func (n Network) rpcBlocked() bool {
	_, err := n.endpointCooldown(n.rpc)
	return err != nil
}

func (n Network) cooldownDelay(defaultDelay time.Duration) time.Duration {
	until, _ := n.endpointCooldown(n.rpc)
	if until.IsZero() {
		return defaultDelay
	}
	return max(time.Second, time.Until(until))
}

// A receipt or a lease check can fail on a different service from the RPC.
// Keep the retry time with the error, without retaining the URL or payload.
type apiRetryError struct {
	error
	until time.Time
}

func (e apiRetryError) Unwrap() error { return e.error }

// QuoteRetryAt is for unsigned, read-only estimates. Daily exhaustion,
// access denials and ambiguous broadcasts never schedule a new payment.
func QuoteRetryAt(err error) int64 {
	var retry apiRetryError
	if errors.As(err, &retry) && interruptedNodeRequest(err) && !errors.Is(err, errAPIDailyLimit) {
		return retry.until.UnixMilli()
	}
	return 0
}

func (n Network) retryDelay(err error, defaultDelay time.Duration) time.Duration {
	var retry apiRetryError
	if errors.As(err, &retry) {
		return max(time.Second, time.Until(retry.until))
	}
	return n.cooldownDelay(defaultDelay)
}

// Called with the scheduler lock. Discard idle scopes after key or route changes.
func (s *apiScheduler) lane(scope quotaScope, now time.Time) *quotaLane {
	if s.lanes == nil {
		s.lanes = make(map[quotaScope]*quotaLane)
	}
	if !now.Before(s.pruneAt) {
		for id, lane := range s.lanes {
			if len(lane.waiters) == 0 && lane.paying == 0 && !lane.backgroundAt.After(now) && !lane.recoverUntil.After(now) && !lane.blockedUntil.After(now) &&
				(len(lane.charges) == 0 || now.Sub(lane.charges[len(lane.charges)-1].at) >= time.Second) {
				delete(s.lanes, id)
			}
		}
		s.pruneAt = now.Add(time.Minute)
	}
	if s.lanes[scope] == nil {
		s.lanes[scope] = &quotaLane{}
	}
	return s.lanes[scope]
}

func (lane *quotaLane) signal() {
	if len(lane.waiters) > 0 {
		select {
		case lane.waiters[0].wake <- struct{}{}:
		default:
		}
	}
}

func (lane *quotaLane) delay(now time.Time, limit, cost int) time.Duration {
	for len(lane.charges) > 0 && now.Sub(lane.charges[0].at) >= time.Second {
		lane.charges = lane.charges[1:]
	}
	used := cost
	for i := len(lane.charges) - 1; i >= 0; i-- {
		charge := lane.charges[i]
		used += charge.cost
		if used > limit {
			return charge.at.Add(time.Second).Sub(now)
		}
	}
	return 0
}

// Keep a gap for the next payment step, including while the previous HTTP
// response is in flight. Do not reserve across user input or receipt timers.
func (c node) protectPayment(req *http.Request) func() {
	s := c.requests
	scope, _, _ := c.requestQuota(req)
	s.mu.Lock()
	lane := s.lane(scope, time.Now())
	lane.paying++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		lane.paying--
		if lane.paying == 0 {
			lane.backgroundAt = time.Now().Add(350 * time.Millisecond)
			lane.signal()
		}
	}
}

func (c node) cooldown(req *http.Request, delay time.Duration, cause error) time.Time {
	s := c.requests
	if s == nil || req.URL.Scheme != "https" {
		return time.Time{}
	}
	scope, _, _ := c.requestQuota(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	lane := s.lane(scope, now)
	if cause == errAPIRateLimit || cause == errServiceOverloaded {
		// Concurrent failures belong to one outage. Back off only if a new
		// attempt after the cooldown was limited again. Respect Retry-After.
		if lane.backoff == 0 || !now.Before(lane.recoverUntil) {
			lane.backoff = 30 * time.Second
		} else if !now.Before(lane.blockedUntil) {
			lane.backoff = min(4*time.Minute, 2*lane.backoff)
		}
		if delay == 0 {
			delay = lane.backoff + rand.N(lane.backoff/10)
		}
	}
	if until := now.Add(delay); until.After(lane.blockedUntil) {
		lane.blockedUntil = until
		lane.cause = cause
		lane.signal()
	}
	if cause == errAPIRateLimit || cause == errServiceOverloaded {
		lane.recoverUntil = lane.blockedUntil.Add(time.Minute)
	}
	return lane.blockedUntil
}

func (c node) awaitRequest(req *http.Request) error {
	ctx, s := req.Context(), c.requests
	if s == nil || req.URL.Scheme != "https" {
		return ctx.Err()
	}
	scope, limit, cost := c.requestQuota(req)
	return s.wait(ctx, scope, requestPriority(ctx), limit, cost)
}

var errBroadcastDeferred = errors.New("已保存签名，节点暂不可用，尚未广播，请核对原交易后重播")

// FIFO within a priority. Only the head times quota replenishment. Background
// scans also bound how long they hold a shared slot behind a payment.
func (s *apiScheduler) wait(ctx context.Context, scope quotaScope, priority walletPriority, limit, cost int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := time.Now()
	lane := s.lane(scope, queued)
	background := priority >= priorityMonitor
	paymentWait := 2 * time.Second
	if background {
		// One ordinary RPC must fit even after an entire scan budget is spent.
		limit = max(cost, limit-min(cost, max(1, limit/3)))
		// A history page timeout reduces the next interval. Leave at least
		// half the remaining page budget for the actual request.
		if deadline, ok := ctx.Deadline(); ok {
			paymentWait = min(paymentWait, deadline.Sub(queued)/2)
		}
	}
	w := &quotaWaiter{priority, make(chan struct{}, 1)}
	pos := len(lane.waiters)
	for pos > 0 && lane.waiters[pos-1].priority > priority {
		pos--
	}
	lane.waiters = slices.Insert(lane.waiters, pos, w)
	defer func() {
		i := slices.Index(lane.waiters, w)
		lane.waiters = slices.Delete(lane.waiters, i, i+1)
		lane.signal()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		// Never hold a wallet command lock through a long provider block.
		if left := lane.blockedUntil.Sub(now); left > time.Second {
			if priority == priorityBroadcast {
				return errBroadcastDeferred
			}
			if lane.cause == errAPIDailyLimit {
				return apiRetryError{errAPIDailyLimit, lane.blockedUntil}
			}
			cause := nodeTransportError{error: fmt.Errorf("%w（约 %d 秒）", lane.cause, int(left.Seconds())+1), throttled: lane.cause != errAPIUnavailable}
			return apiRetryError{cause, lane.blockedUntil}
		}
		var wakeAt <-chan time.Time
		if background && (lane.paying > 0 || now.Before(lane.backgroundAt)) {
			delay := paymentWait - now.Sub(queued)
			if delay <= 0 {
				// Stop this entire pass so later reads cannot immediately requeue
				// or switch providers. The normal scan loop retries the same cursor.
				if cancel, ok := ctx.Value(scanCancelKey{}).(context.CancelFunc); ok {
					cancel()
				}
				return context.Canceled
			}
			if lane.paying == 0 {
				delay = min(delay, lane.backgroundAt.Sub(now))
			}
			wakeAt = time.After(delay)
		} else if lane.waiters[0] == w {
			delay := max(lane.blockedUntil.Sub(now), lane.delay(now, limit, cost))
			if background && now.Before(lane.recoverUntil) && len(lane.charges) > 0 {
				last := lane.charges[len(lane.charges)-1].at
				gap := min(time.Second, lane.backoff/100)
				delay = max(delay, last.Add(gap).Sub(now))
			}
			if delay <= 0 {
				lane.charges = append(lane.charges, quotaCharge{now, cost})
				return nil
			}
			wakeAt = time.After(delay)
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-wakeAt:
		}
		s.mu.Lock()
	}
}
