package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMonitorYieldsSharedSlotsDuringSlowPayment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := NewService("", nil, nil)
		s := service.active
		s.routeContext = t.Context()
		s.vault.data.Count = 1
		s.vault.data.APISettings = map[string]walletAPIConfig{"tron": {Provider: gridProvider, Key: "fixture", Fallback: publicNodeProvider}}
		s.vault.data.Cache = map[string]Snapshot{"tron": {Through: 1700000000000, HistoryFloor: 1, HistorySpan: 60000}}
		s.useNetwork("tron")
		verified := make(chan struct{})
		s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "api.trongrid.io" || req.URL.Path != "/jsonrpc" {
				t.Error("scan leaked into a second request or a standby", req.URL.Host, req.URL.Path)
			}
			if requestPriority(req.Context()) == priorityPayment {
				time.Sleep(10 * time.Second)
			} else {
				<-verified
			}
			return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
		})}
		c := node{s.network, s.client}
		w := monitor{s: s, slots: service.slots, archiveSlots: service.archiveSlots}
		work := s.work(c, 0, tierTestAddress(1))
		live := make(chan liveScan, 1)
		archive := make(chan error, 1)
		go w.readLive(t.Context(), liveScan{work: work}, live)
		go func() { archive <- w.archiveOne(t.Context(), work) }()
		synctest.Wait()
		if len(service.slots) != 2 {
			t.Fatal("both scan slots must be in use before starting the payment")
		}
		payment := make(chan error, 1)
		go func() { payment <- c.verify(withWalletPriority(t.Context(), priorityPayment)) }()
		synctest.Wait()
		close(verified) // Both scans now need further RPCs on the busy node.
		synctest.Wait()
		select {
		case service.slots <- struct{}{}: // An unrelated wallet can take a slot.
			<-service.slots
		case <-time.After(3 * time.Second):
			t.Fatal("slow payment held both scan slots")
		}
		synctest.Wait()
		if len(service.slots) != 0 || len(service.archiveSlots) != 0 || len(payment) != 0 {
			t.Fatal("payment must be in flight when both slots are released")
		}
		if <-archive != context.Canceled || (<-live).err != context.Canceled {
			t.Fatal("scans did not yield silently while payment was still in flight")
		}
		if current := s.vault.data.Cache[work.key]; current.Through != work.before.Through || current.HistorySpan != work.before.HistorySpan {
			t.Fatal("yield changed the cursor or history width")
		}
		// A late page should yield before its own timeout can halve the range.
		round, stop := withScanTimeout(withWalletPriority(t.Context(), priorityArchive))
		defer stop()
		page, end := context.WithTimeout(round, time.Second)
		defer end()
		if err := c.verify(page); err != context.Canceled || round.Err() != context.Canceled {
			t.Fatal("payment exhausted the page budget", err)
		}
		if err := <-payment; err != nil {
			t.Fatal(err)
		}
		if usage := c.usage.snapshot(); len(usage) != 3 || usage[0].Requests != 1 || usage[1].Requests != 1 || usage[2].Requests != 1 {
			t.Fatal("queued scans spent quota", usage)
		}
		if err := c.verify(withWalletPriority(t.Context(), priorityMonitor)); err != nil {
			t.Fatal("scan queue did not resume", err)
		}
	})
}

func TestBatchReceiptPollingHandsBackToMonitor(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	owner := s.vault.addresses.TRON
	task := BatchTask{ID: "batch", From: owner, Network: "tron", State: "running", PendingHash: "pending"}
	p := Entry{TaskID: task.ID, Network: task.Network, Activity: Activity{Hash: task.PendingHash, State: "unknown", From: owner}, Raw: []byte{1}}
	other := p
	other.Hash = "older"
	single := p
	single.TaskID, single.Hash = "", "single"
	if err := s.vault.change(func(d *accountState) {
		d.Batches = []BatchTask{task}
		d.Payments = []Entry{p, other, single}
	}); err != nil {
		t.Fatal(err)
	}
	r := &batchRun{id: task.ID, node: node{Network: s.network}, epoch: paymentEpoch.Load(), expires: time.Now().Add(time.Minute)}
	s.runs = map[string]*batchRun{r.id: r}
	defer delete(s.runs, r.id)
	check := func(hashes ...string) {
		t.Helper()
		var got []string
		for _, entry := range s.work(r.node, 0, owner).pending {
			got = append(got, entry.Hash)
		}
		if !slices.Equal(got, hashes) {
			t.Fatalf("receipt ownership: got %v want %v", got, hashes)
		}
	}
	check("older", "single")
	r.expires = time.Now().Add(-time.Minute)
	check("pending", "older", "single")
	r.expires = time.Now().Add(time.Minute)
	r.epoch++
	check("pending", "older", "single")
	delete(s.runs, r.id)
	check("pending", "older", "single")
}

func TestRefreshFeedback(t *testing.T) {
	for _, tc := range []struct {
		result      scanResult
		state, text string
	}{
		{scanResult{}, "complete", "余额和活动已刷新"},
		{scanResult{more: true}, "catching-up", "正在同步最新活动"},
		{scanResult{balancesRead: 2, message: "索引超时"}, "partial", "余额已刷新，活动未更新"},
		{scanResult{balancesRead: 1, historyRead: true, message: "代币节点繁忙"}, "partial", "1/2 项余额已刷新，活动已刷新"},
		{scanResult{message: "节点不可用"}, "failed", "余额未更新，活动未更新"},
		{scanResult{incomingRead: true, message: "SQD 暂不可用"}, "partial", "已核对稳定币入账"},
		{scanResult{incomingRead: true, more: true, message: "索引超时"}, "partial", "正在同步稳定币入账，其他活动未更新"},
		{scanResult{historyRead: true, message: "节点超时"}, "partial", "活动已刷新，稳定币入账核对未完成"},
	} {
		n := tc.result.refreshNotice(ScanNotice{}, networks[6], nil)
		if n.RefreshState != tc.state || !strings.Contains(n.Message, tc.text) {
			t.Errorf("%s: %+v", tc.state, n)
		}
	}
}

// Both read-only RPC and indexer are reachable only through the test SOCKS route.
func TestIncrementalActivityAndBackgroundWallet(t *testing.T) {
	var head atomic.Int64
	head.Store(100)
	var online atomic.Bool
	online.Store(true)
	var rpcCalls atomic.Int64
	var batchSize atomic.Int64
	batchSize.Store(2)
	const token = "0x1111111111111111111111111111111111111111"
	const owner = "0x9858EfFD232B4033E47d90003D41EC34EcaEda94"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			http.Error(w, "offline", 503)
			return
		}
		rpcCalls.Add(1)
		if r.Method == "GET" {
			if strings.HasSuffix(r.URL.Path, "/blocks") {
				emit(w, []any{map[string]any{"height": head.Load()}})
			} else {
				emit(w, map[string]any{"items": []any{}})
			}
			return
		}
		var q struct {
			Method string
			Params []json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&q)
		var out any
		switch q.Method {
		case "eth_chainId":
			out = "0x1"
		case "eth_getBalance":
			out = "0x1"
		case "eth_call":
			out = fmt.Sprintf("0x%064x", 11)
		case "eth_getBlockByNumber":
			out = map[string]string{"number": fmt.Sprintf("0x%x", head.Load()), "timestamp": "0x69ab9190"}
		case "eth_getLogs":
			var filter struct {
				From, To string
				Start    string `json:"fromBlock"`
				End      string `json:"toBlock"`
			}
			json.Unmarshal(q.Params[0], &filter)
			var start, end int64
			fmt.Sscanf(filter.Start, "0x%x", &start)
			fmt.Sscanf(filter.End, "0x%x", &end)
			logs := []any{}
			for height := start; height <= end; height++ {
				if height < 100 {
					continue
				}
				for i := 0; i < int(batchSize.Load())+1; i++ {
					kind := transferTopic
					if i == 1 {
						kind = approvalTopic
					}
					c := token
					if i == 2 {
						c = "0x2222222222222222222222222222222222222222"
					}
					topics := []string{"0x" + kind, "0x" + strings.Repeat("0", 24) + strings.ToLower(owner[2:]), "0x" + strings.Repeat("0", 24) + strings.Repeat("3", 40)}
					if i == 0 {
						topics[1], topics[2] = topics[2], topics[1]
					}
					logs = append(logs, map[string]any{"address": c, "transactionHash": fmt.Sprintf("0x%064x", height), "blockNumber": fmt.Sprintf("0x%x", height), "logIndex": fmt.Sprintf("0x%x", i), "topics": topics, "data": fmt.Sprintf("0x%064x", 144)})
				}
			}
			out = logs
		default:
			t.Errorf("unexpected RPC %s", q.Method)
		}
		emit(w, map[string]any{"result": out})
	})
	mgr, _, n := fixtureClient(t, handler)
	n.Assets = []Asset{nativeAsset("ETH", 18), {Symbol: "USDT", Contract: token, Decimals: 6}}
	s := NewSession(t.TempDir(), bridge(mgr))
	s.catalog = []Network{n}
	defer s.Close()
	populate(t, s)
	notes := make(chan ScanNotice, 12)
	w := newMonitor(s, make(chan struct{}, 2), make(chan struct{}, 1), func(n ScanNotice) { notes <- n })
	defer func() { w.stop(); <-w.done }()
	nextActivity := func() ScanNotice {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case n := <-notes:
				if n.Count > 0 {
					return n
				}
			case <-timeout:
				t.Fatal("missing activity")
			}
		}
	}
	wait := func(check func() bool) {
		t.Helper()
		until := time.Now().Add(6 * time.Second)
		for time.Now().Before(until) {
			s.mu.Lock()
			ok := check()
			s.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("scan timed out")
	}
	wait(func() bool { return s.vault.data.Cache[n.ID].Through == 100 })
	if len(notes) != 0 {
		t.Fatal("initial history notified")
	}
	head.Store(101)
	w.prioritize(true)
	if note := nextActivity(); note.Count != 2 || note.Asset != token || note.Network != n.ID || note.Wallet != s.vault.account.ID || note.WalletName != "测试账户" || note.AccountName != "账户 1" || note.Number != 1 || note.Direction != "到账" || note.Hash != fmt.Sprintf("0x%064x", 101) || note.Event != "0" || note.Kind != "" {
		t.Fatal("wrong notification", note)
	}
	s.mu.Lock()
	snap := s.vault.data.Cache[n.ID]
	s.mu.Unlock()
	if len(snap.History) != 4 || !slices.ContainsFunc(snap.History, func(a Activity) bool { return a.Kind == "approval" }) {
		t.Fatal("duplicate or unrelated event in cache", len(snap.History))
	}
	online.Store(false)
	head.Store(103)
	w.prioritize(true)
	select {
	case note := <-notes:
		if note.RefreshState != "failed" || note.Message == "" {
			t.Fatal("unexpected notice while disconnected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing refresh response")
	}
	s.mu.Lock()
	if s.vault.data.Cache[n.ID].Through != 101 {
		t.Fatal("cursor advanced on failure")
	}
	s.mu.Unlock()
	failed := run(t, s, Command{Action: "summary-view"}).(View)
	if failed.MonitorIssue == nil || failed.MonitorIssue.RetryAt <= nowMS() || failed.Snapshot.MonitorCheckedAt == 0 || failed.Snapshot.MonitorCheckedAt != snap.MonitorCheckedAt {
		t.Fatal("monitor failure lost the last committed timestamp or omitted retry", failed.MonitorIssue)
	}
	online.Store(true)
	w.prioritize(true)
	wait(func() bool { return s.vault.data.Cache[n.ID].Through == 103 })
	if note := nextActivity(); note.Count != 4 {
		t.Fatal("missing catch-up events", note.Count)
	}
	if run(t, s, Command{Action: "view"}).(View).MonitorIssue != nil {
		t.Fatal("successful scan did not clear the monitor error")
	}
	w.prioritize(true)
	select {
	case note := <-notes:
		if note.Count != 0 || note.RefreshState != "complete" || note.Message != "余额和活动已刷新" {
			t.Fatal("duplicate activity", note)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manual refresh timeout")
	}
	s.mu.Lock()
	before := s.vault.data.Cache[n.ID].Through
	s.mu.Unlock()
	batchSize.Store(45)
	head.Store(104)
	w.prioritize(true)
	if note := nextActivity(); note.Count != 45 {
		t.Fatal("same transaction logs lost in busy block", note.Count)
	}
	s.mu.Lock()
	saved := s.vault.data.Cache[n.ID]
	s.mu.Unlock()
	if before != 103 || saved.Through != 104 || len(saved.History) != 53 {
		t.Fatal("busy block cache", len(saved.History))
	}
	w.prioritize(true)
	select {
	case note := <-notes:
		if note.Count != 0 {
			t.Fatal("duplicate catch-up")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh timed out")
	}
	if rpcCalls.Load() == 0 {
		t.Fatal("wallet did not use bound route")
	}
}

func TestMonitorVisitsAllAccountsAndNetworksWithoutPage(t *testing.T) {
	online := map[string]bool{}
	var funded atomic.Bool
	var mu sync.Mutex
	m, _, n := fixtureClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			emit(w, map[string]any{"items": []any{map[string]int{"height": 8}}})
			return
		}
		var q struct {
			Method string
			Params []json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&q)
		var result any
		switch q.Method {
		case "eth_chainId":
			result = "0x1"
			if r.URL.Path == "/custom" {
				result = "0x63"
			}
		case "eth_getBlockByNumber":
			result = map[string]string{"number": "0x8"}
		case "eth_getBalance":
			var owner string
			json.Unmarshal(q.Params[0], &owner)
			mu.Lock()
			online[r.URL.Path+owner] = true
			mu.Unlock()
			result = "0x0"
			if funded.Load() && r.URL.Path == "/custom" {
				result = "0x20"
			}
		default:
			t.Errorf("unexpected %s", q.Method)
		}
		emit(w, map[string]any{"result": result})
	}))
	n.Assets = []Asset{n.native()}
	n.indexer = ""
	other := n
	other.ID, other.ChainID = "evm-99", 99
	other.rpc += "/custom"
	test := n
	test.ID = "test"
	test.Test = true
	test.rpc += "/test"
	s := NewSession(t.TempDir(), bridge(m))
	s.catalog = []Network{n, other, test}
	defer s.Close()
	populate(t, s)
	child := run(t, s, Command{Action: "add-account"}).(View)
	run(t, s, Command{Action: "rename-account", ID: child.Open.ID, Number: 1, Name: "日常开销"})
	run(t, s, Command{Action: "rename-account", ID: child.Open.ID, Number: 2, Name: "店铺收款"})
	notes := make(chan ScanNotice, 8)
	w := newMonitor(s, make(chan struct{}, 2), make(chan struct{}, 1), func(n ScanNotice) { notes <- n })
	defer func() { w.stop(); <-w.done }()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		mu.Lock()
		count := len(online)
		mu.Unlock()
		if count >= 4 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	mu.Lock()
	if len(online) != 4 {
		t.Error("did not scan both accounts on both enabled networks", online)
	}
	for key := range online {
		if strings.HasPrefix(key, "/test") {
			t.Error("unused testnet contacted")
		}
	}
	mu.Unlock()
	view := run(t, s, Command{Action: "view"}).(View)
	if view.Number != 2 || view.Network != n.ID || len(notes) != 0 {
		t.Fatal("initial scan changed the view or notified")
	}
	v := run(t, s, Command{Action: "network", Network: other.ID}).(View)
	for deadline := time.Now().Add(4 * time.Second); v.Snapshot.Balances["native"].Value != "0"; {
		if time.Now().After(deadline) {
			t.Fatal("second account has no initial custom balance")
		}
		time.Sleep(15 * time.Millisecond)
		v = run(t, s, Command{Action: "view"}).(View)
	}
	funded.Store(true)
	w.prioritize(true)
	run(t, s, Command{Action: "select-account", Number: 1})
	for {
		select {
		case n := <-notes:
			if n.RefreshState != "" {
				continue
			}
			if n.Kind != "balance" || n.Wallet != view.Open.ID || n.WalletName != "测试账户" || n.AccountName != "店铺收款" || n.Number != 2 || n.Network != other.ID || n.Asset != "native" || n.Hash != "" {
				t.Fatal("incorrect native balance notice", n)
			}
			return
		case <-time.After(6 * time.Second):
			t.Fatal("missing custom native balance increase")
		}
	}
}

func TestImportedTokenStartsMonitoringAcrossAccounts(t *testing.T) {
	var notices atomic.Int32
	svc := NewService(t.TempDir(), nil, func(ScanNotice) { notices.Add(1) })
	defer svc.Close()
	execute := func(q Command) any {
		t.Helper()
		value, err := svc.Execute(t.Context(), q)
		if err != nil {
			t.Fatal(q.Action, err)
		}
		return value
	}
	first := execute(Command{Action: "import", Name: "Token fixture", Count: 2, Words: publicWords, Password: testPassword}).(View)
	second := execute(Command{Action: "select-account", Number: 2}).(View)
	owner1 := strings.ToLower(first.Addresses.EVM[2:])
	owner2 := strings.ToLower(second.Addresses.EVM[2:])
	mgr, _, n := fixtureClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch q.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_getBlockByNumber":
			result = map[string]string{"number": "0x8", "hash": fmt.Sprintf("0x%064x", 8)}
		case "eth_getBalance":
			result = "0x0"
		case "eth_call":
			var call struct{ Data string }
			if err := json.Unmarshal(q.Params[0], &call); err != nil {
				t.Error(err)
				return
			}
			switch {
			case strings.HasSuffix(call.Data, owner1):
				result = fmt.Sprintf("0x%064x", 1_000_000)
			case strings.HasSuffix(call.Data, owner2):
				result = fmt.Sprintf("0x%064x", 2_000_000)
			default:
				t.Errorf("unexpected balance address %s", call.Data)
			}
		case "eth_getLogs":
			result = []any{}
		default:
			t.Errorf("unexpected method %s", q.Method)
		}
		emit(w, map[string]any{"result": result})
	}))
	n.ID, n.indexer, n.Test = "sepolia", "", true
	n.Assets = []Asset{n.native()}
	s := svc.active
	s.mu.Lock()
	s.connect = bridge(mgr)
	s.catalog = []Network{n}
	s.mu.Unlock()
	execute(Command{Action: "network", Network: n.ID})
	execute(Command{Action: "bind", RouteID: "test-route"})
	wait := func(ready func(a, b Snapshot) bool) {
		t.Helper()
		until := time.Now().Add(6 * time.Second)
		for {
			s.mu.Lock()
			a, b := s.vault.data.Cache[n.ID], s.vault.data.Cache["1/"+n.ID]
			s.mu.Unlock()
			if ready(a, b) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("account 1 and 2 balances stalled: %v %v", a.Balances, b.Balances)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	wait(func(a, b Snapshot) bool { return a.Through == 8 && b.Through == 8 })
	q := Command{Action: "inspect-token", Network: n.ID, Contract: sepoliaUSDC.Contract}
	execute(q)
	q.Action = "add-token"
	execute(q)
	execute(Command{Action: "select-account", Number: 1})
	key := sepoliaUSDC.key()
	wait(func(a, b Snapshot) bool {
		return a.Balances[key].Value == "1" && b.Balances[key].Value == "2" && a.Quiet[key] == 8 && b.Quiet[key] == 8 && a.HistoryComplete && b.HistoryComplete
	})
	if v := execute(Command{Action: "summary-view"}).(View); v.Number != 1 || v.Snapshot.Balances[key].Value != "1" || notices.Load() != 0 {
		t.Fatal("background monitoring changed the visible account or emitted an import notice", v.Number, notices.Load())
	}
}

func TestMonitorSlowAccountDoesNotBlockAnother(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var slowCalls atomic.Int32
	var slowOwner string
	mgr, _, network := fixtureClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch q.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_getBlockByNumber":
			result = map[string]string{"number": "0x8", "hash": fmt.Sprintf("0x%064x", 8)}
		case "eth_getBalance":
			var owner string
			if err := json.Unmarshal(q.Params[0], &owner); err != nil {
				t.Error(err)
				return
			}
			if owner == slowOwner {
				if slowCalls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			result = "0x0"
		default:
			t.Errorf("unexpected method %s", q.Method)
		}
		emit(w, map[string]any{"result": result})
	}))
	network.ID, network.indexer, network.Test = "evm-1", "", true
	network.Assets = []Asset{network.native()}
	s := NewSession(t.TempDir(), bridge(mgr))
	s.catalog = []Network{network}
	defer s.Close()
	populate(t, s)
	slowOwner = s.vault.addresses.EVM
	run(t, s, Command{Action: "add-account"})
	run(t, s, Command{Action: "network", Network: network.ID})
	w := newMonitor(s, make(chan struct{}, 2), make(chan struct{}, 1), nil)
	defer func() { w.stop(); <-w.done }()
	defer close(release)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first account did not begin its read")
	}
	when := time.Now()
	for {
		v := run(t, s, Command{Action: "summary-view"}).(View)
		if v.Number == 2 && v.Snapshot.Through == 8 && v.Snapshot.MonitorCheckedAt != 0 {
			t.Logf("second account synced after %v with first still waiting", time.Since(when))
			break
		}
		if time.Since(when) > 4*time.Second {
			t.Fatal("second account stalled behind the slow account")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if slowCalls.Load() != 1 || !w.busy(network.ID, 1) {
		t.Fatal("first account request was duplicated or cancelled")
	}
}

func TestMonitorStandbyKeepsCompletedHistory(t *testing.T) {
	s, _ := quickFixture(t, "bsc")
	for _, wrongChain := range []bool{false, true} {
		n := s.network
		n.requests = &apiScheduler{}
		n.rpc, n.indexer = "https://primary.invalid", "https://index.invalid"
		n.api.standby = apiPreset{id: "backup", rpc: "https://backup.invalid", indexer: n.indexer}
		var indexReads, balances, checks, primaryTips, backupTips int
		client := &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "index.invalid" {
				if req.URL.Path != "/finalized-head" {
					t.Fatal("unexpected history request", req.URL.Path)
				}
				indexReads++
				return apiReply(map[string]int{"number": 123}, 200), nil
			}
			var q struct{ Method string }
			if err := json.NewDecoder(req.Body).Decode(&q); err != nil {
				return nil, err
			}
			var result any
			switch q.Method {
			case "eth_chainId":
				checks++
				result = "0x38"
				if wrongChain && req.URL.Host == "backup.invalid" {
					result = "0x1"
				}
			case "eth_getBalance":
				balances++
				result = "0x1"
			case "eth_call":
				balances++
				result = fmt.Sprintf("0x%064x", 2)
			case "eth_getBlockByNumber":
				if req.URL.Host == "primary.invalid" {
					primaryTips++
					return apiReply(nil, 503), nil
				}
				backupTips++
				result = map[string]string{"number": "0x7b", "hash": fmt.Sprintf("0x%064x", 123)}
			default:
				t.Fatal("unexpected RPC", q.Method)
			}
			return apiReply(map[string]any{"result": result}, 200), nil
		})}
		work := scanWork{c: node{n, client}, owner: s.vault.addresses.EVM, before: Snapshot{Through: 123, IncomingThrough: 123}}
		result, err := work.read(t.Context())
		if err != nil || !result.historyRead || !result.usedStandby || result.snap.HistoryAt == 0 || result.balancesRead != len(n.Assets) {
			t.Fatalf("lost completed activity or balances: %v, history=%v, balances=%d, message=%s", err, result.historyRead, result.balancesRead, result.message)
		}
		if indexReads != 1 || balances != len(n.Assets) || checks != 2 || primaryTips != 1 {
			t.Fatalf("unexpected replay: index=%d balances=%d checks=%d primary=%d", indexReads, balances, checks, primaryTips)
		}
		if wrongChain && (backupTips != 0 || result.incomingRead || result.message == "") || !wrongChain && (backupTips != 1 || !result.incomingRead || result.message != "") {
			t.Fatalf("bad standby verification: wrongChain=%v, tips=%d, incoming=%v, message=%s", wrongChain, backupTips, result.incomingRead, result.message)
		}
	}
}

func TestMonitorSharedTronIndexBlockedOnce(t *testing.T) {
	n := networks[2]
	n.Assets = []Asset{n.native()}
	n.requests = &apiScheduler{}
	n.api.standby = apiPresets(n)[1]
	var indexReads int
	client := &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.trongrid.io" {
			t.Fatal("tried alternate RPC for blocked shared index", req.URL.Host)
		}
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
		case "/wallet/getaccount":
			return apiReply(map[string]int{"balance": 100}, 200), nil
		case "/wallet/getaccountresource":
			return apiReply(map[string]int{"freeNetLimit": 600}, 200), nil
		case "/walletsolidity/getnowblock":
			return apiReply(map[string]any{"blockID": strings.Repeat("a", 64), "block_header": map[string]any{"raw_data": map[string]int64{"number": 1, "timestamp": 12345}}}, 200), nil
		case "/v1/accounts/owner/transactions":
			indexReads++
			return apiReply(nil, 429), nil
		default:
			t.Fatal("unexpected path", req.URL.Path)
			return nil, nil
		}
	})}
	work := scanWork{c: node{n, client}, owner: "owner", before: Snapshot{Through: 10000}}
	result, err := work.read(t.Context())
	if err != nil || result.historyRead || result.usedStandby || result.balancesRead != 1 || result.snap.Through != work.before.Through || indexReads != 1 || !n.rpcBlocked() {
		t.Fatalf("shared index retried or cursor advanced: %v, reads=%d through=%d, balances=%d", err, indexReads, result.snap.Through, result.balancesRead)
	}
}

func TestMonitorReusesBalancesWhileCatchingUp(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	n := s.network
	n.requests = nil // Count requests independently of provider pacing.
	owner := s.vault.addresses.TRON
	const day = int64(24 * time.Hour / time.Millisecond)
	const first = 1_700_000_000_000
	head := first + 4*day
	var calls int
	var payment bool
	client := &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		calls++
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
		case "/wallet/getaccountresource":
			return apiReply(map[string]int{"energyLimit": 64000}, 200), nil
		case "/wallet/getaccount":
			return apiReply(map[string]any{"address": owner, "balance": calls * 1_000_000}, 200), nil
		case "/wallet/triggerconstantcontract":
			return apiReply(map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{fmt.Sprintf("%064x", 1)}}, 200), nil
		case "/walletsolidity/getnowblock":
			return apiReply(map[string]any{"blockID": fmt.Sprintf("%064x", head), "block_header": map[string]any{"raw_data": map[string]int64{"number": head / 3000, "timestamp": head}}}, 200), nil
		case "/v1/accounts/" + owner + "/transactions":
			rows := []indexedTronTx{}
			if payment {
				var tx indexedTronTx
				tx.ID, tx.At = fmt.Sprintf("%064x", 1), head
				data := fmt.Sprintf(`{"ret":[{"contractRet":"SUCCESS"}],"raw_data":{"contract":[{"type":"TransferContract","parameter":{"value":{"owner_address":%q,"to_address":%q,"amount":1}}}]}}`, tierTestAddress(2), owner)
				if err := json.Unmarshal([]byte(data), &tx); err != nil {
					t.Fatal(err)
				}
				rows = append(rows, tx)
			}
			return apiReply(map[string]any{"success": true, "data": rows}, 200), nil
		case "/v1/accounts/" + owner + "/transactions/trc20":
			return apiReply(map[string]any{"success": true, "data": []any{}}, 200), nil
		default:
			t.Fatal("unexpected request", req.URL.Path)
			return nil, nil
		}
	})}
	s.vault.data.Cache[n.ID] = Snapshot{Through: first}
	monitorCtx := withWalletPriority(t.Context(), priorityMonitor)
	read := func(ctx context.Context, want int) scanResult {
		t.Helper()
		start := calls
		work := s.work(node{n, client}, 0, owner)
		work.quietHead = first + 4*day
		r, err := work.read(ctx)
		if err != nil || r.message != "" || calls-start != want {
			t.Fatalf("live scan sent %d requests, want %d: %v %s", calls-start, want, err, r.message)
		}
		s.vault.data.Cache[n.ID] = r.snap
		return r
	}
	for range 4 {
		read(t.Context(), 7)
	}
	fullReads := calls
	calls = 0
	s.vault.data.Cache[n.ID] = Snapshot{Through: first}
	start := read(monitorCtx, 7)
	for i := 2; i <= 4; i++ {
		page := read(monitorCtx, 4)
		if page.snap.Through != first+int64(i)*day || page.more != (i != 4) || page.snap.Balances["native"] != start.snap.Balances["native"] || page.snap.Resources != start.snap.Resources {
			t.Fatal("cached balance changed or history stopped advancing")
		}
	}
	t.Logf("four TRON pages: %d requests with full reads, %d with automatic catch-up", fullReads, calls)
	head += 3000
	payment = true
	deposit := read(monitorCtx, 7)
	if len(deposit.fresh) != 1 || deposit.snap.Balances["native"] == start.snap.Balances["native"] || deposit.snap.Resources == start.snap.Resources {
		t.Fatal("new deposit did not refresh funds or generate an event")
	}
	payment = false
	head += 3000
	read(t.Context(), 7) // Manual refresh.
	// Another chain is selected. Continue following this chain's address
	// index, while skipping just one idle balance refresh.
	s.network = networks[0]
	setAge := func(age time.Duration) {
		snap := s.vault.data.Cache[n.ID]
		for key, b := range snap.Balances {
			b.At = time.Now().Add(-age).UnixMilli()
			snap.Balances[key] = b
		}
	}
	setAge(70 * time.Second)
	head += 3000
	read(monitorCtx, 4)
	setAge(125 * time.Second)
	head += 3000
	read(monitorCtx, 7)
	s.network = n
	s.vault.data.Payments = []Entry{{Network: n.ID, Rental: &rentalWait{}, Activity: Activity{State: "confirmed"}}}
	head += 3000
	read(monitorCtx, 7) // The rent is confirmed but the resources are still outstanding.
	s.vault.data.Payments = []Entry{{Network: n.ID, Activity: Activity{Hash: "pending"}, Raw: []byte{1}}}
	if work := s.work(node{n, client}, 0, owner); work.balanceUntil > nowMS() || len(work.pending) != 1 {
		t.Fatal("pending receipt used cached funds")
	}
}
