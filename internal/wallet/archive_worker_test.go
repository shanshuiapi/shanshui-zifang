package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestOverlappingScansMergeOnlyChangedLedgerRows(t *testing.T) {
	old := Activity{Hash: "0x10", Asset: "native", From: "sender", To: "owner", State: "pending", At: 1}
	legacy := Activity{Hash: "0x20", Asset: "token", From: "sender", To: "owner", Amount: "1"}
	before := Snapshot{HistoryAt: 1, History: []Activity{old, legacy}}
	confirmed := old
	confirmed.State, confirmed.Height, confirmed.At = "confirmed", 10, 1000
	other := Activity{Hash: "0x30", Asset: "native", At: 2000}
	current := Snapshot{HistoryAt: 2, History: []Activity{other, confirmed, legacy}}
	a := legacy
	a.At, a.Height, a.Event = 500, 5, "3"
	b := a
	b.Event = "4"
	read := Snapshot{HistoryAt: 2, History: []Activity{old, a, b}}
	mergeScanRows(&current, before, read)
	if len(current.History) != 4 || current.HistoryAt != 3 || !slices.Contains(current.History, confirmed) || !slices.Contains(current.History, other) || !slices.Contains(current.History, a) || !slices.Contains(current.History, b) {
		t.Fatalf("stale page reverted a correction, duplicated a legacy transfer, or lost another event: %+v", current)
	}
}

func TestArchiveYieldsToBatchWithoutBlockingLiveRefresh(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	n := s.network
	n.Test, n.Assets = true, []Asset{n.native()}
	s.catalog = []Network{n}
	s.useNetwork(n.ID)
	s.link = quickReady{}
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	const head = int64(1000)
	seed := Snapshot{Through: head, HistoryAnchor: head, HistoryStart: head, HistoryFloor: 1, HistoryStarts: map[string]int64{"native": head}}
	if err := s.vault.change(func(d *accountState) { d.Cache[n.ID] = seed }); err != nil {
		t.Fatal(err)
	}
	started, canceled := make(chan struct{}), make(chan struct{})
	var pages atomic.Int32
	var monitorRead, manualRead atomic.Bool
	owner := s.vault.addresses.TRON
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
		case "/wallet/getaccount":
			return apiReply(map[string]any{"address": owner, "balance": 1_000_000}, 200), nil
		case "/wallet/getaccountresource":
			switch req.Context().Value(priorityKey{}) {
			case priorityMonitor:
				monitorRead.Store(true)
			case nil:
				manualRead.Store(true)
			default:
				t.Error("unexpected resource query priority")
			}
			return apiReply(map[string]int64{"freeNetLimit": 600}, 200), nil
		case "/walletsolidity/getnowblock", "/walletsolidity/getblockbynum":
			return apiReply(map[string]any{"blockID": fmt.Sprintf("%064x", 1), "block_header": map[string]any{"raw_data": map[string]int64{"number": 1, "timestamp": head}}}, 200), nil
		case "/v1/accounts/" + owner + "/transactions":
			if req.URL.Query().Get("max_timestamp") != "999" || req.Context().Value(priorityKey{}) != priorityArchive {
				t.Error("wrong historical window or priority")
			}
			if pages.Add(1) == 1 {
				close(started)
				<-req.Context().Done()
				close(canceled)
				return nil, req.Context().Err()
			}
			return apiReply(map[string]any{"success": true, "data": []any{}}, 200), nil
		}
		return nil, fmt.Errorf("unexpected API request %s", req.URL.Path)
	})}
	refreshed := make(chan ScanNotice, 1)
	w := newMonitor(s, make(chan struct{}, 2), make(chan struct{}, 1), func(n ScanNotice) { refreshed <- n })
	defer func() { w.stop(); <-w.done }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not begin")
	}
	s.mu.Lock()
	r := &batchRun{id: "batch", node: node{n, s.client}, epoch: paymentEpoch.Load(), expires: time.Now().Add(time.Minute)}
	s.runs = map[string]*batchRun{r.id: r}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.runs, r.id)
		s.mu.Unlock()
	}()
	w.prioritize(true)
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("active batch did not interrupt the shared archive slot")
	}
	select {
	case note := <-refreshed:
		if note.RefreshState != "complete" {
			t.Fatal("manual refresh failed", note.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual refresh blocked by active batch")
	}
	var turn uint64
	if _, ok := w.nextArchive(&turn, scanPick{network: n.ID}); ok {
		t.Fatal("history restarted during a batch")
	}
	s.mu.Lock()
	before := s.vault.data.Cache[n.ID]
	delete(s.runs, r.id)
	s.mu.Unlock()
	if before.HistoryStart != head || before.ArchiveCheckedAt != 0 || before.MonitorCheckedAt == 0 || !monitorRead.Load() || !manualRead.Load() {
		t.Fatal("interruption committed an incomplete page or skipped live monitoring")
	}
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		v := run(t, s, Command{Action: "summary-view"}).(View)
		if v.Snapshot.HistoryComplete && v.ArchiveIssue == nil && pages.Load() == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("interrupted page was not retried from its original cursor")
}

func TestArchiveWaitsForSharedTronIndexWithoutProbingHealthyRPC(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	n := s.network
	n.useAPI(apiPresets(n)[1], "")
	s.catalog = []Network{n}
	s.useNetwork(n.ID)
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("blocked address index caused an unnecessary %s request", r.URL.Path)
		return nil, nil
	})}
	w := &monitor{s: s, slots: make(chan struct{}, 2), archiveSlots: make(chan struct{}, 1)}
	work := s.work(node{s.network, s.client}, 0, s.vault.addresses.TRON)
	index, _ := http.NewRequest(http.MethodGet, n.indexer, nil)
	work.c.cooldown(index, 90*time.Second, errAPIRateLimit)
	if work.c.rpcBlocked() {
		t.Fatal("TronGrid index cooldown affected PublicNode RPC")
	}
	err := w.archiveOne(t.Context(), work)
	if !errors.Is(err, errAPIRateLimit) {
		t.Fatal("expected the index cooldown", err)
	}
	s.finishArchive(work, err)
	issue := s.scanIssues[work.key].archive
	if issue == nil || issue.delay < 88*time.Second || issue.delay > 90*time.Second {
		t.Fatal("archive did not honor the index retry time", issue)
	}
	if err := work.c.tronIndexCooldown(&tronReceiptPage{}); err != nil {
		t.Fatal("a receipt continuation must still be able to use the separate RPC", err)
	}
}

func TestArchiveRejectsWrongCheckpointsAndLateReset(t *testing.T) {
	n := networks[0]
	n.indexer, n.rpc = "", "https://wallet.invalid"
	old := Snapshot{Through: 1000, HistoryStart: 800, HistoryStarts: map[string]int64{ethUSDT.key(): 800},
		MonitorBlock: &BlockCheckpoint{Height: 1000, Hash: fmt.Sprintf("0x%064x", 1000)}}
	copyBlock := *old.MonitorBlock
	old.IncomingBlock = &copyBlock
	bad := true
	var headerReads, logReads int
	started, release := make(chan struct{}), make(chan struct{})
	s := NewSession(t.TempDir(), nil)
	defer s.Close()
	v := run(t, s, Command{Action: "import", Name: "Archive reset", Words: publicWords, Password: testPassword}).(View)
	s.catalog = []Network{n}
	s.useNetwork(n.ID)
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		var q struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		var result any
		switch q.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_getBlockByNumber":
			headerReads++
			hash := copyBlock.Hash
			if bad {
				hash = fmt.Sprintf("0x%064x", 123)
			}
			result = map[string]string{"number": "0x3e8", "hash": hash}
		case "eth_getLogs":
			logReads++
			if logReads == 1 {
				close(started)
				<-release
			}
			result = []any{}
		default:
			return nil, fmt.Errorf("unexpected method %q", q.Method)
		}
		return apiReply(map[string]any{"result": result}, 200), nil
	})}
	if err := s.vault.change(func(d *accountState) { d.Cache[n.ID] = old }); err != nil {
		t.Fatal(err)
	}
	w := &monitor{s: s, slots: make(chan struct{}, 2), archiveSlots: make(chan struct{}, 1)}
	work := s.work(node{n, s.client}, 0, v.Addresses.EVM)
	work.verifyCursor = true
	if err := w.archiveOne(t.Context(), work); err == nil || headerReads != 1 || logReads != 0 || !s.vault.data.Cache[n.ID].archiveProgressEqual(old) {
		t.Fatalf("archive accepted an unverified checkpoint (%v; headers %d, logs %d)", err, headerReads, logReads)
	} else {
		s.finishArchive(work, err)
	}
	failed := run(t, s, Command{Action: "summary-view"}).(View)
	if failed.ArchiveIssue == nil || failed.ArchiveIssue.RetryAt <= nowMS() || failed.MonitorIssue != nil || failed.Snapshot.ArchiveCheckedAt != 0 {
		t.Fatal("missing scoped history error or incorrect monitor status", failed.ArchiveIssue)
	}
	for range 7 {
		s.finishArchive(work, errors.New("HTTP 429 https://node.invalid/?key=private-value"))
	}
	issue := run(t, s, Command{Action: "view"}).(View).ArchiveIssue
	if issue.delay != 5*time.Minute || issue.Message != "服务繁忙或请求受限" {
		t.Fatal("invalid archive delay or unredacted error", issue)
	}
	bad = false
	result := make(chan error, 1)
	go func() { result <- w.archiveOne(t.Context(), work) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("archive did not start")
	}
	if headerReads != 2 {
		close(release)
		t.Fatal("identical monitor checkpoints were read more than once")
	}
	v = run(t, s, Command{Action: "reset-history", ID: v.Open.ID, Number: v.Number, Network: n.ID}).(View)
	s.finishArchive(work, context.DeadlineExceeded)
	if v.ArchiveIssue != nil || run(t, s, Command{Action: "view"}).(View).ArchiveIssue != nil {
		t.Fatal("reset kept an old failure or accepted a stale retry")
	}
	close(release)
	if err := <-result; !errors.Is(err, context.Canceled) || !s.vault.data.Cache[n.ID].archiveProgressEqual(v.Snapshot) || v.Snapshot.HistoryComplete {
		t.Fatalf("late successful read changed the reset generation: %v", err)
	}
}

func TestIndependentWorkersResumeCompleteAndReset(t *testing.T) {
	const base = 20000
	var head, archives atomic.Int64
	var narrow, stopPage atomic.Bool
	var interruptedEnd, resumedEnd atomic.Int64
	nextRequest := make(chan struct{})
	head.Store(base)
	started, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	archiveInterrupted := make(chan struct{})
	first.Store(true)
	asset := Asset{Symbol: "TOK", Contract: "0x1111111111111111111111111111111111111111", Decimals: 6}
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
		case "eth_getBalance":
			result = "0x0"
		case "eth_call":
			result = fmt.Sprintf("0x%064x", 0)
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(q.Params[0], &tag)
			height := head.Load()
			if tag != "finalized" {
				height, _ = strconv.ParseInt(tag, 0, 64)
			}
			result = map[string]string{"number": fmt.Sprintf("0x%x", height), "hash": fmt.Sprintf("0x%064x", height), "timestamp": fmt.Sprintf("0x%x", height)}
		case "eth_getLogs":
			var filter struct {
				FromBlock, ToBlock string
				Topics             []json.RawMessage
			}
			_ = json.Unmarshal(q.Params[0], &filter)
			lo, _ := strconv.ParseInt(filter.FromBlock, 0, 64)
			hi, _ := strconv.ParseInt(filter.ToBlock, 0, 64)
			if hi < base {
				archives.Add(1)
				if narrow.Load() && hi-lo+1 > 512 {
					emit(w, map[string]any{"error": map[string]any{"code": -32005, "message": "block range limit"}})
					return
				}
				if narrow.Load() && hi < base-1000 {
					if stopPage.Swap(false) {
						interruptedEnd.Store(hi)
						close(nextRequest)
						<-r.Context().Done()
						return
					}
					resumedEnd.CompareAndSwap(0, hi)
				}
				if first.Swap(false) {
					close(started)
					select {
					case <-r.Context().Done():
						close(archiveInterrupted)
						return
					case <-release:
					}
				}
			}
			logs := []map[string]any{}
			if len(filter.Topics) == 3 {
				for _, h := range []int64{60, base + 1, base + 20, base + 700, base + 701} {
					if h < lo || h > hi {
						continue
					}
					log := incomingTestLog(asset)
					var recipient string
					_ = json.Unmarshal(filter.Topics[2], &recipient)
					log["topics"].([]string)[2] = recipient
					log["transactionHash"], log["blockNumber"] = fmt.Sprintf("0x%064x", h), fmt.Sprintf("0x%x", h)
					logs = append(logs, log)
				}
			}
			result = logs
		default:
			t.Errorf("unexpected RPC %s", q.Method)
			return
		}
		emit(w, map[string]any{"result": result})
	}))
	n.ID, n.Test, n.indexer = "evm-1", true, ""
	n.Assets = []Asset{n.native(), asset}
	dir := t.TempDir()
	svc := NewService(dir, bridge(mgr), nil)
	notes := make(chan ScanNotice, 16)
	svc.notice = func(n ScanNotice) {
		if n.Count > 0 {
			notes <- n
		}
	}
	defer svc.Close()
	// The session factory uses the production network catalog; replace it with
	// this local-only node before issuing bind (and again after re-opening).
	command := func(q Command) View {
		t.Helper()
		v, err := svc.Execute(t.Context(), q)
		if err != nil {
			t.Fatal(q.Action, err)
		}
		return v.(View)
	}
	v := command(Command{Action: "import", Name: "Worker fixture", Words: publicWords, Password: testPassword})
	id := v.Open.ID
	selectNetwork := func() {
		s := svc.active
		s.mu.Lock()
		s.catalog = []Network{n}
		s.useNetwork(n.ID)
		s.mu.Unlock()
		command(Command{Action: "network", Network: n.ID})
	}
	selectNetwork()
	command(Command{Action: "bind", RouteID: "test-route"})
	refresh := func() {
		t.Helper()
		if _, err := svc.Execute(t.Context(), Command{Action: "refresh", Network: n.ID}); err != nil {
			t.Fatal(err)
		}
	}
	state := func() Snapshot { return command(Command{Action: "view"}).Snapshot }
	waitFor := func(f func(Snapshot) bool) Snapshot {
		t.Helper()
		until := time.Now().Add(8 * time.Second)
		for time.Now().Before(until) {
			v := state()
			if f(v) {
				return v
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timeout: %+v", state())
		return Snapshot{}
	}
	waitFor(func(v Snapshot) bool { return v.Through == base })
	select {
	case <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("silent archive never started")
	}
	command(Command{Action: "network", Network: n.ID})
	head.Store(base + 1)
	refresh()
	// The historical RPC is blocked. Live monitoring and reads must still run.
	waitFor(func(v Snapshot) bool { return v.Through == base+1 && len(v.History) == 1 })
	select {
	case <-archiveInterrupted:
		t.Fatal("browsing networks canceled the background history request")
	default:
	}
	select {
	case note := <-notes:
		if note.Hash != fmt.Sprintf("0x%064x", base+1) {
			t.Fatal("wrong live event", note)
		}
	case <-time.After(time.Second):
		t.Fatal("live payment not notified")
	}
	close(release)
	want := waitFor(func(v Snapshot) bool { return v.HistoryComplete && len(v.History) == 2 })
	if want.ArchiveFirst == nil || want.ArchiveFirst.Height != 60 {
		t.Fatal("missing earliest confirmed event", want.ArchiveFirst)
	}
	command(Command{Action: "lock"})
	// Advance the node past one entire monitor page while the wallet is locked.
	head.Store(base + 700)
	oldCalls := archives.Load()
	command(Command{Action: "unlock", ID: id, Password: testPassword})
	selectNetwork()
	waitRoute(t, svc.active.link)
	refresh()
	waitFor(func(v Snapshot) bool { return v.Through > base+1 })
	head.Store(base + 701)
	refresh()
	got := waitFor(func(v Snapshot) bool { return v.Through == base+701 })
	if len(got.History) != 5 || got.ArchiveFirst == nil || got.ArchiveFirst.Height != 60 {
		t.Fatalf("reopen lost historical or offline deposits: %+v", got)
	}
	if got.ArchiveCheckedAt == 0 || got.ArchiveCheckedAt != want.ArchiveCheckedAt || got.MonitorCheckedAt == 0 {
		t.Fatalf("incorrect durable times on reopen: archive=%d, expected=%d, monitor=%d", got.ArchiveCheckedAt, want.ArchiveCheckedAt, got.MonitorCheckedAt)
	}
	select {
	case note := <-notes:
		if note.Count != 1 || note.Hash != fmt.Sprintf("0x%064x", base+701) {
			t.Fatalf("offline catch-up notified: %+v", note)
		}
	case <-time.After(time.Second):
		t.Fatal("new arrival after reopening did not notify")
	}
	if now := archives.Load(); now != oldCalls {
		t.Fatalf("completed history re-scanned on reopen: %d→%d", oldCalls, now)
	}
	narrow.Store(true)
	stopPage.Store(true)
	reset := command(Command{Action: "reset-history", ID: id, Number: 1, Network: n.ID}).Snapshot
	if reset.Through != got.Through || reset.HistoryGeneration != got.HistoryGeneration+1 || reset.HistoryComplete {
		t.Fatalf("reset changed live cursor or failed to reopen archive: %+v", reset)
	}
	select {
	case <-nextRequest:
	case <-time.After(10 * time.Second):
		t.Fatal("reset did not schedule more historical pages")
	}
	partial := state()
	if partial.HistoryStart != interruptedEnd.Load()+1 || partial.HistoryComplete {
		t.Fatal("uncommitted page advanced reverse cursor", partial.HistoryStart, interruptedEnd.Load())
	}
	command(Command{Action: "lock"})
	command(Command{Action: "unlock", ID: id, Password: testPassword})
	selectNetwork()
	waitRoute(t, svc.active.link)
	waitFor(func(v Snapshot) bool { return resumedEnd.Load() != 0 })
	if resumedEnd.Load() != interruptedEnd.Load() {
		t.Fatalf("missed unfinished page on reopen: first upper bound=%d want=%d", resumedEnd.Load(), interruptedEnd.Load())
	}
	narrow.Store(false)
	rescanned := waitFor(func(v Snapshot) bool { return v.HistoryComplete })
	if len(rescanned.History) != len(got.History) || rescanned.Through != got.Through || archives.Load() <= oldCalls || len(notes) != 0 {
		t.Fatal("manual rescan lost, duplicated or notified an existing record")
	}
}

func TestArchiveStartsIndependentlyAndFirstLivePageCannotSkipGap(t *testing.T) {
	const archiveTip, liveTip = 1000, 4000
	var head, lowestLive atomic.Int64
	head.Store(liveTip)
	var initial atomic.Bool
	initial.Store(true)
	liveStarted, release := make(chan struct{}), make(chan struct{})
	asset := Asset{Symbol: "TOK", Contract: "0x1111111111111111111111111111111111111111", Decimals: 6}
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
		case "eth_getBalance", "eth_call":
			result = "0x0"
		case "eth_getBlockByNumber":
			var tag string
			_ = json.Unmarshal(q.Params[0], &tag)
			h := head.Load()
			if tag != "finalized" {
				h, _ = strconv.ParseInt(tag, 0, 64)
			}
			result = map[string]string{"number": fmt.Sprintf("0x%x", h), "hash": fmt.Sprintf("0x%064x", h), "timestamp": fmt.Sprintf("0x%x", h)}
		case "eth_getLogs":
			var f struct {
				FromBlock, ToBlock string
				Topics             []json.RawMessage
			}
			_ = json.Unmarshal(q.Params[0], &f)
			lo, _ := strconv.ParseInt(f.FromBlock, 0, 64)
			hi, _ := strconv.ParseInt(f.ToBlock, 0, 64)
			if hi == liveTip && initial.Swap(false) {
				head.Store(archiveTip)
				close(liveStarted)
				select {
				case <-r.Context().Done():
					return
				case <-release:
				}
			}
			if lo == archiveTip+1 {
				lowestLive.Store(lo)
			}
			rows := []map[string]any{}
			if len(f.Topics) == 3 {
				var recipient string
				_ = json.Unmarshal(f.Topics[2], &recipient)
				for _, h := range []int64{200, 2000, 3900} {
					if h < lo || h > hi {
						continue
					}
					row := incomingTestLog(asset)
					row["transactionHash"], row["blockNumber"] = fmt.Sprintf("0x%064x", h), fmt.Sprintf("0x%x", h)
					row["topics"].([]string)[2] = recipient
					rows = append(rows, row)
				}
			}
			result = rows
		default:
			t.Errorf("unexpected %s", q.Method)
			return
		}
		emit(w, map[string]any{"result": result})
	}))
	n.ID, n.indexer, n.Test = "evm-1", "", true
	n.Assets = []Asset{n.native(), asset}
	svc := NewService(t.TempDir(), bridge(mgr), nil)
	defer svc.Close()
	// Fix the ordering of the overlapping first reads even on a slow host.
	svc.archiveSlots <- struct{}{}
	if _, err := svc.Execute(t.Context(), Command{Action: "import", Name: "Two first heads", Words: publicWords, Password: testPassword}); err != nil {
		t.Fatal(err)
	}
	s := svc.active
	s.mu.Lock()
	s.catalog = []Network{n}
	s.useNetwork(n.ID)
	s.mu.Unlock()
	if _, err := svc.Execute(t.Context(), Command{Action: "network", Network: n.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Execute(t.Context(), Command{Action: "bind", RouteID: "test-route"}); err != nil {
		t.Fatal(err)
	}
	waitRoute(t, s.link)
	if _, err := svc.Execute(t.Context(), Command{Action: "refresh", Network: n.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-liveStarted:
		<-svc.archiveSlots
	case <-time.After(6 * time.Second):
		t.Fatal("live window never started")
	}
	wait := func(ready func(Snapshot) bool) Snapshot {
		t.Helper()
		until := time.Now().Add(12 * time.Second)
		for time.Now().Before(until) {
			value, err := svc.Execute(t.Context(), Command{Action: "view"})
			if err != nil {
				t.Fatal(err)
			}
			v := value.(View).Snapshot
			if ready(v) {
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("timed out waiting for durable history")
		return Snapshot{}
	}
	archived := wait(func(v Snapshot) bool { return v.HistoryComplete && v.Through == 0 })
	if archived.HistoryAnchor != archiveTip || len(archived.History) != 1 || archived.History[0].Height != 200 {
		t.Fatal("archive did not finish without a live cursor", archived)
	}
	head.Store(liveTip)
	close(release)
	final := wait(func(v Snapshot) bool { return v.Through == liveTip })
	if lowestLive.Load() != archiveTip+1 || len(final.History) != 3 || final.History[1].Height != 2000 || !final.HistoryComplete || final.HistoryAnchor != archiveTip {
		t.Fatalf("first monitor jumped the gap above the independent archive: %+v", final)
	}
}

func TestQueuedScansRejectChangedAPI(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		t.Error("dispatched stale scan to", req.URL.Host)
		return apiReply(nil, 503), nil
	})}
	w := &monitor{s: s, slots: make(chan struct{}, 1), archiveSlots: make(chan struct{}, 1)}
	work := s.work(node{s.network, s.client}, 0, s.vault.addresses.TRON)
	checkCanceled := func() {
		t.Helper()
		completed := make(chan liveScan, 1)
		w.readLive(t.Context(), liveScan{work: work}, completed)
		if scan := <-completed; !errors.Is(scan.err, context.Canceled) {
			t.Fatal("live scan accepted old API", scan.err)
		}
		if err := w.archiveOne(t.Context(), work); !errors.Is(err, context.Canceled) {
			t.Fatal("archive accepted old API", err)
		}
	}
	w.changingAPI = true
	checkCanceled()
	s.vault.data.APISettings = map[string]walletAPIConfig{"tron": {Provider: publicNodeProvider}}
	s.useNetwork("tron")
	w.changingAPI = false
	checkCanceled()
	updated := s.work(node{s.network, s.client}, 0, s.vault.addresses.TRON)
	if !w.canStartScan(updated, true) || !w.canStartScan(updated, false) {
		t.Fatal("new API stayed blocked")
	}
}

func TestArchiveStandbyRechecksPrimaryCursor(t *testing.T) {
	s, _ := quickFixture(t, "ethereum")
	n := s.network
	n.rpc, n.indexer = "https://primary.invalid", ""
	n.Assets = []Asset{n.native(), ethUSDT}
	n.api.standby = apiPreset{id: "backup", rpc: "https://backup.invalid"}
	s.catalog = []Network{n}
	s.useNetwork(n.ID)
	s.routeContext, s.cancelRoute = context.WithCancel(t.Context())
	const head = int64(20001)
	block := &BlockCheckpoint{Height: head, Hash: fmt.Sprintf("0x%064x", head)}
	seed := Snapshot{Through: head, MonitorBlock: block, HistoryStart: head, HistoryStarts: map[string]int64{ethUSDT.key(): head}}
	if err := s.vault.change(func(d *accountState) { d.Cache[n.ID] = seed }); err != nil {
		t.Fatal(err)
	}
	var primaryChecks, standbyChecks, primaryLogs, standbyLogs int
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		var q struct{ Method string }
		if err := json.NewDecoder(req.Body).Decode(&q); err != nil {
			return nil, err
		}
		var result any
		primary := req.URL.Host == "primary.invalid"
		switch q.Method {
		case "eth_chainId":
			result = "0x1"
		case "eth_getBlockByNumber":
			hash := block.Hash
			if primary {
				primaryChecks++
				if primaryChecks == 2 {
					hash = fmt.Sprintf("0x%064x", head-1)
				}
			} else {
				standbyChecks++
			}
			result = map[string]string{"number": fmt.Sprintf("0x%x", head), "hash": hash}
		case "eth_getLogs":
			if primary {
				primaryLogs++
				return apiReply(nil, 503), nil
			}
			standbyLogs++
			result = []any{}
		default:
			t.Fatalf("unexpected method %q", q.Method)
		}
		return apiReply(map[string]any{"result": result}, 200), nil
	})}
	w := &monitor{s: s, slots: make(chan struct{}, 1), archiveSlots: make(chan struct{}, 1)}
	step := func() error {
		return w.archiveOne(t.Context(), s.work(node{s.network, s.client}, 0, s.vault.addresses.EVM))
	}
	if err := step(); err != nil {
		t.Fatal(err)
	}
	advanced := s.vault.data.Cache[n.ID]
	if advanced.HistoryStart >= head || primaryLogs != 1 || standbyLogs != 2 || primaryChecks != 1 || standbyChecks != 1 {
		t.Fatalf("failed page not resumed: start=%d, logs=%d/%d checks=%d/%d", advanced.HistoryStart, primaryLogs, standbyLogs, primaryChecks, standbyChecks)
	}
	// Clear the cooldown without waiting for a wall-clock timeout.
	s.requests = &apiScheduler{}
	s.useNetwork(n.ID)
	if err := step(); err == nil || primaryChecks != 2 || primaryLogs != 1 || !s.vault.data.Cache[n.ID].archiveProgressEqual(advanced) {
		t.Fatalf("unchecked return to primary: %v, checks=%d logs=%d", err, primaryChecks, primaryLogs)
	}
}
