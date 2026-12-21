package wallet

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWalletRetryAfterDelay(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{" 12 ", 12 * time.Second},
		{"-1", 0}, {"0", 0}, {"invalid", 0},
		{"18446744073709551615", 5 * time.Minute},
		{now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
		{now.Add(24 * time.Hour).Format(http.TimeFormat), 5 * time.Minute},
	} {
		if got := retryAfterDelay(tc.value, now); got != tc.want {
			t.Errorf("%q gave %s, want %s", tc.value, got, tc.want)
		}
	}
}

func TestWalletAPILimitResponses(t *testing.T) {
	const private = "private-node-payload"
	const grid = "https://api.trongrid.io"
	const public = "https://tron-rpc.publicnode.com"
	for _, tc := range []struct {
		name, origin  string
		status        int
		payload       any
		cause         error
		retry, denied bool
	}{
		{"index 403", grid, 403, map[string]any{"error": "The key exceeds the frequency limit " + private, "success": false}, errAPIRateLimit, true, false},
		{"temporary block", grid, 403, map[string]string{"Error": "Request frequency is too high, suspended for 30s"}, errAPIRateLimit, true, false},
		{"expired key", grid, 403, map[string]string{"error": "Invalid key " + private, "request": "frequency limit"}, nil, false, true},
		{"wrong service", public, 403, map[string]string{"Error": "frequency limit"}, nil, false, true},
		{"wrong credentials", grid, 401, map[string]string{"message": "too many requests"}, nil, false, true},
		{"daily", grid, 429, map[string]string{"message": "Daily Credit allowance exhausted"}, errAPIDailyLimit, false, false},
		{"generic limit", public, 429, map[string]string{"error": private}, errAPIRateLimit, true, false},
		{"overloaded", public, 529, nil, errServiceOverloaded, true, false},
		{"unavailable", public, 503, nil, nil, true, false},
		{"successful HTTP error", grid, 200, map[string]string{"Error": "The key exceeds the frequency limit"}, errAPIRateLimit, true, false},
		{"RPC error", grid, 200, map[string]any{"error": map[string]string{"message": "too many requests " + private}}, errAPIRateLimit, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := networks[2]
			n.useAPI(apiPresets(n)[1], private)
			n.requests = &apiScheduler{}
			calls := 0
			c := node{n, &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				calls++
				res := apiReply(tc.payload, tc.status)
				res.Header.Set("Retry-After", "12")
				return res, nil
			})}}
			read := func() error {
				return c.json(t.Context(), "GET", tc.origin+"/"+private+"?secret="+private, nil, &struct{}{})
			}
			err := read()
			var refused archiveUnavailable
			if err == nil || tc.cause != nil && !errors.Is(err, tc.cause) || interruptedNodeRequest(err) != tc.retry || errors.As(err, &refused) != tc.denied {
				t.Fatalf("wrong classification: %v", err)
			}
			if strings.Contains(err.Error(), private) || strings.Contains(err.Error(), "://") || strings.Contains(scanErrorText(err), "授权") != tc.denied {
				t.Fatalf("unexpected user-facing error: %v / %s", err, scanErrorText(err))
			}
			if !tc.denied && tc.cause != errAPIDailyLimit {
				if err := read(); !interruptedNodeRequest(err) || calls != 1 {
					t.Fatalf("second request was not deferred: %v, calls=%d", err, calls)
				}
			} else if tc.denied {
				if err := read(); !errors.As(err, &refused) || calls != 2 {
					t.Fatalf("access denial created a cooldown: %v, calls=%d", err, calls)
				}
			}
		})
	}
}

func TestWalletFallbackCooldown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		transport error
		fallback  bool
		blocked   bool
	}{
		{"fallback 503", 503, nil, true, true},
		{"fallback 408", 408, nil, true, true},
		{"no fallback", 503, nil, false, false},
		{"disconnected", 0, errors.New("private-node-payload"), true, true},
		{"canceled", 0, context.Canceled, true, false},
		{"caller timeout", 0, context.DeadlineExceeded, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := networks[2]
			n.requests = &apiScheduler{}
			if tc.fallback {
				n.api.standby = apiPresets(n)[1]
			}
			calls := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := node{n, &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.transport != nil {
					if tc.transport == context.DeadlineExceeded {
						cancel()
					}
					return nil, tc.transport
				}
				return apiReply(nil, tc.status), nil
			})}}
			if _, err := c.tronResources(ctx, "owner"); err == nil || strings.Contains(err.Error(), "private-node-payload") {
				t.Fatal("unexpected transport error", err)
			}
			_, _ = c.tronResources(t.Context(), "owner")
			if (calls == 1) != tc.blocked {
				t.Fatal("wrong fallback cooldown", calls)
			}
		})
	}
}

func TestWalletSimulationCooldown(t *testing.T) {
	calls := 0
	n := networks[2]
	n.requests = &apiScheduler{}
	c := node{n, &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return apiReply(map[string]string{"Error": "The key exceeds the frequency limit"}, http.StatusOK), nil
	})}}
	if _, err := c.tokenBalance(t.Context(), tierTestAddress(1), tronUSDT); !errors.Is(err, errAPIRateLimit) || !strings.Contains(err.Error(), "余额查询") {
		t.Fatal("simulation lost quota classification", err)
	}
	if _, err := c.tronResources(t.Context(), tierTestAddress(1)); !interruptedNodeRequest(err) || calls != 1 {
		t.Fatal("simulation did not share the cooldown with other resource queries", err, calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.tronResources(ctx, tierTestAddress(1)); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("cancellation was hidden by cooldown", err)
	}
}
