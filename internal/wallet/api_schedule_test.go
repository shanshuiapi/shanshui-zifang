package wallet

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestWalletAPIQuotaPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &apiScheduler{}
		key := quotaScope{service: "fixture"}
		start := time.Now()
		if err := s.wait(t.Context(), key, priorityInteractive, 1, 1); err != nil {
			t.Fatal(err)
		}
		results := make(chan string, 6)
		queue := func(ctx context.Context, name string, p walletPriority) {
			go func() {
				if err := s.wait(ctx, key, p, 1, 1); err != nil {
					if !errors.Is(err, context.Canceled) || name != "cancel" {
						t.Errorf("%s: %v", name, err)
					}
					return
				}
				results <- name
			}()
			synctest.Wait()
		}
		ctx, cancel := context.WithCancel(t.Context())
		queue(t.Context(), "archive", priorityArchive)
		queue(t.Context(), "monitor", priorityMonitor)
		queue(t.Context(), "first", priorityPayment)
		queue(t.Context(), "second", priorityPayment)
		queue(ctx, "cancel", priorityBroadcast)
		queue(t.Context(), "broadcast", priorityBroadcast)
		cancel()
		for i, want := range []string{"broadcast", "first", "second", "monitor", "archive"} {
			if got := <-results; got != want || time.Since(start) != time.Duration(i+1)*time.Second {
				t.Fatalf("got %s at %s, want %s", got, time.Since(start), want)
			}
		}
		if len(s.lanes[key].waiters) != 0 {
			t.Fatal("waiters leaked")
		}
	})
}

func TestWalletAPIQuotaScopeAndCost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := node{Network: networks[2]}
		c.requests = &apiScheduler{}
		c.quotaRoute = 1
		call := func(n node, path string) error {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, n.rpc+path, nil)
			n.authorizeAPI(req)
			return n.awaitRequest(req)
		}
		start := time.Now()
		for _, path := range []string{"/v1/accounts/test/transactions/trc20", "/jsonrpc", "/wallet/broadcasthex"} {
			if err := call(c, path); err != nil {
				t.Fatal(err)
			}
		}
		if time.Since(start) != time.Second {
			t.Fatal("weighted index and RPC budget not shared")
		}
		block := func(n node) {
			req, _ := http.NewRequest(http.MethodPost, n.rpc, nil)
			n.authorizeAPI(req)
			n.cooldown(req, time.Minute, errAPIDailyLimit)
		}
		block(c)
		other := c
		other.quotaRoute++
		if !errors.Is(call(c, "/jsonrpc"), errAPIDailyLimit) || call(other, "/jsonrpc") != nil {
			t.Fatal("anonymous cooldown not isolated by route")
		}
		grid := apiPresets(c.Network)[0]
		c.useAPI(grid, "example-key-a")
		other.useAPI(grid, "example-key-a")
		block(c)
		if !errors.Is(call(other, "/jsonrpc"), errAPIDailyLimit) {
			t.Fatal("one key consumed two independent budgets")
		}
		other.useAPI(grid, "example-key-b")
		if err := call(other, "/jsonrpc"); err != nil {
			t.Fatal("different key was blocked", err)
		}
		other.useAPI(apiPresets(networks[2])[1], "example-key-a")
		if err := call(other, "/wallet/getnowblock"); err != nil {
			t.Fatal("index cooldown blocked unrelated RPC", err)
		}
		if _, cause := other.endpointCooldown(other.indexer); cause != errAPIDailyLimit {
			t.Fatal("index quota lost")
		}
		block(other)
		for _, host := range []string{other.api.solidity, other.api.jsonRPC} {
			if _, cause := other.endpointCooldown(host); cause != errAPIDailyLimit {
				t.Fatal("provider split over RPC subdomains")
			}
		}
		time.Sleep(2 * time.Minute)
		if err := call(c, "/jsonrpc"); err != nil || len(c.requests.lanes) != 1 {
			t.Fatal("idle quotas not released")
		}
	})
}

func TestWalletAPIBroadcastQueueRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := node{networks[2], &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			t.Error("broadcast escaped after lock or during cooldown")
			return apiReply(nil, 500), nil
		})}}
		c.requests = &apiScheduler{}
		req, _ := http.NewRequest(http.MethodPost, c.rpc+"/wallet/broadcasthex", nil)
		for range 2 {
			if err := c.awaitRequest(req); err != nil {
				t.Fatal(err)
			}
		}
		result := make(chan error, 1)
		p := Entry{Raw: []byte{1}, Expires: nowMS() + 60000}
		go func() { result <- c.broadcastPayment(t.Context(), p, paymentEpoch.Load()) }()
		synctest.Wait()
		InvalidatePaymentGrants()
		if err := <-result; !errors.Is(err, errPaymentInvalidated) {
			t.Fatal("queued grant survived lock", err)
		}
		c.cooldown(req, time.Minute, errAPIUnavailable)
		if err := c.broadcastPayment(t.Context(), p, paymentEpoch.Load()); !errors.Is(err, errBroadcastDeferred) {
			t.Fatal("blocked broadcast was not distinguished from lost response", err)
		}
	})
}

func TestWalletAPIReadFailover(t *testing.T) {
	for _, tc := range []struct {
		status     int
		withBackup bool
		wrongChain bool
		wantBackup bool
	}{
		{429, false, false, false}, {401, true, false, false}, {403, true, false, false},
		{429, true, false, true}, {529, true, false, true}, {503, true, false, true}, {503, true, true, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			s := NewSession("", nil)
			cfg := walletAPIConfig{Provider: gridProvider, Key: "example-key"}
			if tc.withBackup {
				cfg.Fallback = publicNodeProvider
			}
			n := s.configuredNetwork(networks[2], cfg)
			var calls []string
			c := node{n, &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Host)
				if req.URL.Host == "api.trongrid.io" {
					if req.Header.Get("TRON-PRO-API-KEY") != cfg.Key {
						t.Fatal("missing key")
					}
					return apiReply(nil, tc.status), nil
				}
				if req.Header.Get("TRON-PRO-API-KEY") != "" || req.Header.Get("x-api-key") != "" {
					t.Fatal("cross-service credential")
				}
				id := "0x2b6653dc"
				if tc.wrongChain {
					id = "0x1"
				}
				return apiReply(map[string]string{"result": id}, 200), nil
			})}}
			_, err := readOnRPC(t.Context(), c, func(selected node) (bool, error) { return true, selected.verify(t.Context()) })
			want := []string{"api.trongrid.io"}
			if tc.wantBackup {
				want = append(want, "tron-evm-rpc.publicnode.com")
			}
			if !slices.Equal(calls, want) || (err == nil) != (tc.wantBackup && !tc.wrongChain) {
				t.Fatalf("status %d: requests %v, err %v", tc.status, calls, err)
			}
			if tc.wantBackup {
				if !n.preferredRPC().api.asBackup {
					t.Fatal("cooled-down primary was selected")
				}
				time.Sleep(time.Minute)
				if n.preferredRPC().api.asBackup {
					t.Fatal("primary did not recover")
				}
			}
		})
	}
}
