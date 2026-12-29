package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWalletAPIPaymentGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := NewSession("", nil), NewSession("", nil)
		b.requests = a.requests
		cfg := walletAPIConfig{Provider: gridProvider, Key: "example-a"}
		hold := make(chan struct{})
		entered := make(chan string, 8)
		client := &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
			entered <- req.URL.Path
			if req.URL.Path == "/first" {
				<-hold
			}
			return apiReply(struct{}{}, 200), nil
		})}
		payer := node{a.configuredNetwork(networks[2], cfg), client}
		scan := node{b.configuredNetwork(networks[2], cfg), client}
		invoke := func(ctx context.Context, c node, p walletPriority, path string) error {
			return c.json(withWalletPriority(ctx, p), "GET", c.rpc+path, nil, &struct{}{})
		}
		payment, background := make(chan error, 1), make(chan error, 1)
		go func() { payment <- invoke(t.Context(), payer, priorityPayment, "/first") }()
		if <-entered != "/first" {
			t.Fatal("missing first payment query")
		}
		go func() { background <- invoke(t.Context(), scan, priorityMonitor, "/monitor") }()
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() { canceled <- invoke(ctx, scan, priorityArchive, "/canceled") }()
		synctest.Wait()
		cancel()
		if !errors.Is(<-canceled, context.Canceled) || len(entered) != 0 {
			t.Fatal("background request started during payment")
		}
		other := scan
		other.api.key = "example-b"
		if err := invoke(t.Context(), other, priorityMonitor, "/other"); err != nil || <-entered != "/other" {
			t.Fatal("independent key blocked", err)
		}
		close(hold)
		if err := <-payment; err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if err := invoke(t.Context(), payer, priorityPayment, "/next"); err != nil || <-entered != "/next" {
			t.Fatal("scan took payment gap", err)
		}
		start := time.Now()
		if err := <-background; err != nil || <-entered != "/monitor" || time.Since(start) != 350*time.Millisecond {
			t.Fatal("monitor did not resume promptly", err)
		}
		if got := payer.usage.snapshot(); len(got) != 1 || got[0].Requests != 2 || got[0].Kind != "payment" {
			t.Fatal("wallet counters mixed", got)
		}
	})
}

func TestWalletAPIRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSession("", nil)
		n := s.configuredNetwork(networks[2], walletAPIConfig{})
		retry := ""
		c := node{n, &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			res := apiReply(nil, 429)
			res.Header.Set("Retry-After", retry)
			return res, nil
		})}}
		read := func() error { return c.json(t.Context(), "GET", c.rpc, nil, &struct{}{}) }
		for i, seconds := range []int{30, 60, 120, 240, 240, 7, 30} {
			if i == 5 {
				retry = "7"
			}
			if i == 6 {
				retry = ""
				time.Sleep(time.Minute)
			}
			err := read()
			until, cause := c.endpointCooldown(c.rpc)
			want := time.Duration(seconds) * time.Second
			if cause != errAPIRateLimit || time.Until(until) < want || time.Until(until) > want+want/10 || retry != "" && time.Until(until) != want {
				t.Fatalf("step %d, got %v, %v", i, time.Until(until), cause)
			}
			if !interruptedNodeRequest(err) || QuoteRetryAt(err) != until.UnixMilli() || QuoteRetryAt(read()) != until.UnixMilli() {
				t.Fatal("lost actual retry time", err)
			}
			time.Sleep(time.Until(until))
		}
		if got := c.usage.snapshot(); len(got) != 1 || got[0].Requests != 7 || got[0].HTTP429 != 7 {
			t.Fatal("counted local deferrals", got)
		}
		if !APIAccessDenied(errAPIDailyLimit) || QuoteRetryAt(apiRetryError{errAPIDailyLimit, time.Now().Add(time.Hour)}) != 0 {
			t.Fatal("daily exhaustion scheduled a short retry")
		}
	})
}

func TestWalletAPIRefusalScopeAndStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSession("", nil)
		const private = "private-test-input"
		s.network = s.configuredNetwork(networks[2], walletAPIConfig{Provider: gridProvider, Key: private})
		calls := 0
		c := node{s.network, &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return apiReply(map[string]string{"error": "Invalid API key " + private + "; rate limit info"}, 403), nil
			}
			return apiReply(struct{}{}, 200), nil
		})}}
		read := func(p walletPriority, path string) error {
			return c.json(withWalletPriority(t.Context(), p), "GET", c.rpc+"/v1/accounts/"+path+"?query="+private, nil, &struct{}{})
		}
		for _, err := range []error{read(priorityMonitor, private+"/transactions"), read(priorityArchive, "other/transactions")} {
			if !APIAccessDenied(err) || QuoteRetryAt(err) != 0 || interruptedNodeRequest(err) || strings.Contains(err.Error(), private) {
				t.Fatal("invalid denial handling", err)
			}
		}
		if calls != 1 || c.rpcBlocked() {
			t.Fatal("refusal repeated or blocked whole RPC")
		}
		if err := read(priorityArchive, "other/transactions/trc20"); err != nil {
			t.Fatal("unrelated operation refused", err)
		}
		if err := read(priorityPayment, "other/transactions"); err != nil {
			t.Fatal("payment suppressed", err)
		}
		if err := read(priorityMonitor, "other/transactions"); err != nil || calls != 4 {
			t.Fatal("success did not restore monitor", err)
		}
		got := s.apiSettings().Usage
		if len(got) != 3 || got[1].Kind != "monitor" || got[1].HTTP403 != 1 || got[1].Requests != 2 {
			t.Fatal("stats", got)
		}
		encoded, err := json.Marshal(s.apiSettings())
		if err != nil || strings.Contains(string(encoded), private) {
			t.Fatal("API settings leaked private request data")
		}
		s.detach()
		if len(s.apiSettings().Usage) != 0 {
			t.Fatal("offline view retained previous connection counts")
		}
		s.useNetwork("tron")
		if len(s.apiSettings().Usage) != 0 {
			t.Fatal("counts survived route change")
		}
	})
}

func TestWalletAPIPrivateBudget(t *testing.T) {
	n := networks[5]
	n.requests = &apiScheduler{}
	n.quotaRoute = 1
	preset := n
	n.useAPI(apiPreset{id: customProvider, rpc: preset.rpc + "/", indexer: preset.indexer}, "")
	req, _ := http.NewRequest("POST", n.rpc, nil)
	node{Network: n}.cooldown(req, time.Minute, errAPIRateLimit)
	if !preset.rpcBlocked() {
		t.Fatal("same public service received two anonymous budgets")
	}
	n.rpc = preset.rpc + "/private-subscription/"
	if n.rpcBlocked() {
		t.Fatal("anonymous cooldown affected a private endpoint")
	}
	req, _ = http.NewRequest("POST", n.rpc, nil)
	node{Network: n}.cooldown(req, time.Minute, errAPIRateLimit)
	n.quotaRoute++
	if !n.rpcBlocked() {
		t.Fatal("private subscription ignored its cooldown on another route")
	}
	n.rpc = preset.rpc + "/different-subscription/"
	if n.rpcBlocked() {
		t.Fatal("different private subscriptions shared cooldown")
	}
}

func TestWalletAPIHistoryRefusalIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSession("", nil)
		n := s.configuredNetwork(networks[5], walletAPIConfig{})
		calls := 0
		c := node{n, &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 || calls == 3 {
				return apiReply(nil, 403), nil
			}
			return apiReply(map[string]any{"result": nil}, 200), nil
		})}}
		past, live := withWalletPriority(t.Context(), priorityArchive), withWalletPriority(t.Context(), priorityMonitor)
		block := func(ctx context.Context, height string) error {
			return c.rpcCall(ctx, "eth_getBlockByNumber", []any{height, false}, new(any))
		}
		if !APIAccessDenied(block(past, "0x10")) || !APIAccessDenied(block(live, "0x11")) || calls != 1 {
			t.Fatal("missing archive backoff")
		}
		if err := block(live, "finalized"); err != nil {
			t.Fatal("archive refusal hid the live tip", err)
		}
		if !APIAccessDenied(c.rpcCall(past, "eth_getTransactionReceipt", []any{"old"}, new(any))) {
			t.Fatal("expected archive receipt denial")
		}
		_, err := c.receipt(live, &Entry{Activity: Activity{Hash: "current"}})
		if APIAccessDenied(err) || calls < 4 {
			t.Fatal("historical denial blocked payment checks", err)
		}
		time.Sleep(2 * time.Minute)
		if err := block(past, "0x12"); err != nil {
			t.Fatal("expired refusal persisted", err)
		}
		account, _ := http.NewRequest("GET", tatumHistory+"/transaction/account/owner", nil)
		token, _ := http.NewRequest("GET", tatumHistory+"/transaction/account/owner/trc20", nil)
		if apiMethodID(account, nil) == apiMethodID(token, nil) {
			t.Fatal("Tatum operations share denials")
		}
	})
}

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
