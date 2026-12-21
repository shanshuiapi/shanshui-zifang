package wallet

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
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

// Called with the scheduler lock. Discard idle scopes after key or route changes.
func (s *apiScheduler) lane(scope quotaScope, now time.Time) *quotaLane {
	if s.lanes == nil {
		s.lanes = make(map[quotaScope]*quotaLane)
	}
	if !now.Before(s.pruneAt) {
		for id, lane := range s.lanes {
			if len(lane.waiters) == 0 && !lane.blockedUntil.After(now) &&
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

func (c node) cooldown(req *http.Request, delay time.Duration, cause error) {
	s := c.requests
	if s == nil || delay <= 0 {
		return
	}
	scope, _, _ := c.requestQuota(req)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	lane := s.lane(scope, now)
	if until := now.Add(delay); until.After(lane.blockedUntil) {
		lane.blockedUntil = until
		lane.cause = cause
		lane.signal()
	}
}

func (c node) awaitRequest(req *http.Request) error {
	ctx, s := req.Context(), c.requests
	if s == nil || req.URL.Scheme != "https" {
		return ctx.Err()
	}
	scope, limit, cost := c.requestQuota(req)
	priority, ok := ctx.Value(priorityKey{}).(walletPriority)
	if !ok {
		priority = priorityInteractive
	}
	return s.wait(ctx, scope, priority, limit, cost)
}

var errBroadcastDeferred = errors.New("已保存签名，节点暂不可用，尚未广播，请核对原交易后重播")

// FIFO within a priority. Only the head waits on a timer. A canceled waiter
// releases its place immediately and spends no quota.
func (s *apiScheduler) wait(ctx context.Context, scope quotaScope, priority walletPriority, limit, cost int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lane(scope, time.Now())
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
				return errAPIDailyLimit
			}
			return nodeTransportError{error: fmt.Errorf("%w（约 %d 秒）", lane.cause, int(left.Seconds())+1), throttled: lane.cause != errAPIUnavailable}
		}
		var wakeAt <-chan time.Time
		if lane.waiters[0] == w {
			delay := max(lane.blockedUntil.Sub(now), lane.delay(now, limit, cost))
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
