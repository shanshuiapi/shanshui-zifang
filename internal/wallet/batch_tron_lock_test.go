package wallet

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestTronBatchAddressRecovery(t *testing.T) {
	s, q := quickFixture(t, "tron")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	q.TaskID = "original"
	from := s.vault.addresses.TRON
	rent := Entry{
		Activity: Activity{From: from, Hash: "rent", State: "unknown", Asset: "native", Amount: "2", At: nowMS()},
		Network:  q.Network, TaskID: q.TaskID, Raw: []byte{1, 2, 3},
	}
	// A journal predating fee and resource breakdowns may still say running
	// after a restart. Only the outstanding signature survives the old grant.
	if err := s.vault.change(func(d *accountState) {
		d.RouteID = "test-route"
		d.Batches = []BatchTask{{
			ID: q.TaskID, Network: q.Network, From: from, Mode: "rent", State: "running", RouteID: d.RouteID,
			PendingHash: rent.Hash, PendingKind: "rental", PendingRows: []int{0}, FeeUsed: "0.2",
			Rows: []BatchRow{{State: "renting", RentalHash: rent.Hash}},
		}}
		other := rent
		other.TaskID, other.Hash = "", "unrelated"
		earlier := rent
		earlier.Hash = "earlier"
		d.Payments = []Entry{rent, other, earlier}
	}); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		s.Close()
		view := run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword}).(View)
		if !view.BatchBusy || view.BatchTaskID != q.TaskID {
			t.Fatal("reopened wallet lost the original address reservation")
		}
	}
	reopen()
	confirmed := false
	requests, broadcasts := 0, 0
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, http.StatusOK), nil
		case "/walletsolidity/gettransactioninfobyid":
			var tx struct{ Value string }
			if json.NewDecoder(req.Body).Decode(&tx) != nil || tx.Value != rent.Hash {
				t.Fatal("queried an unrelated transaction")
			}
			if !confirmed {
				return apiReply(struct{}{}, http.StatusOK), nil
			}
			return apiReply(map[string]any{"id": rent.Hash, "blockNumber": 42, "fee": 125000}, http.StatusOK), nil
		case "/wallet/broadcasthex":
			var tx struct{ Transaction string }
			if json.NewDecoder(req.Body).Decode(&tx) != nil || tx.Transaction != "010203" {
				t.Fatal("replay changed the original bytes")
			}
			broadcasts++
			return apiReply(map[string]any{"result": true, "txid": rent.Hash}, http.StatusOK), nil
		default:
			t.Fatalf("unexpected RPC %s", req.URL.Path)
			return nil, nil
		}
	})}
	checkBusy := func(wantReplay string) {
		t.Helper()
		for _, action := range []string{"view", "summary-view"} {
			v := run(t, s, Command{Action: action}).(View)
			if !v.BatchBusy || v.BatchTaskID != q.TaskID {
				t.Fatalf("%s lost the busy address", action)
			}
			if v.BatchReplayHash != wantReplay {
				t.Fatalf("%s offered replay of %q, want %q", action, v.BatchReplayHash, wantReplay)
			}
		}
		before := requests
		for _, action := range []string{"check-payment-pin", "quote", "send", "quote-rental", "set-rental", "clear-rental", "quick-enable", "retry"} {
			blocked := q
			blocked.Action, blocked.Hash = action, "unrelated"
			blocked.PaymentRevision = s.paymentRevision()
			if _, err := s.Execute(t.Context(), blocked); err != errTronBatchBusy {
				t.Fatalf("%s passed the address check: %v", action, err)
			}
		}
		if requests != before {
			t.Fatal("a blocked action reached the node")
		}
	}
	checkBusy(rent.Hash)
	s.runs = map[string]*batchRun{q.TaskID: {id: q.TaskID}}
	defer delete(s.runs, q.TaskID)
	checkBusy("")
	delete(s.runs, q.TaskID)
	s.vault.data.Payments[0].State = "included"
	checkBusy("")
	s.vault.data.Payments[0].State = "unknown"
	run(t, s, Command{Action: "receive"})
	q.Action = "transaction-page"
	run(t, s, q)
	q.Action, q.PIN, q.Hash = "retry", testPIN, "earlier"
	if _, err := s.Execute(t.Context(), q); err != errTronBatchBusy {
		t.Fatal("a different signature in the same task was eligible for replay")
	}
	q.Hash = rent.Hash
	if v := run(t, s, q).(View); !v.BatchBusy || v.Transfer.Hash != rent.Hash || broadcasts != 1 {
		t.Fatal("the pending signature could not be recovered")
	}
	confirmed = true
	q.Action = "batch-check"
	if task := run(t, s, q).(BatchTask); task.PendingHash != "" || task.Rows[0].State != "energy" {
		t.Fatal("manual check lost the paid lease")
	}
	checkBusy("")
	reopen()
	q.Action = "batch-stop"
	run(t, s, q)
	q.Action = "clear-rental"
	if v := run(t, s, q).(View); v.BatchBusy || v.BatchTaskID != "" {
		t.Fatal("stopping the settled lease did not release the address")
	}
}

func TestTronBatchAddressRelease(t *testing.T) {
	s, q := quickFixture(t, "tron")
	from := s.vault.addresses.TRON
	s.vault.data.Batches = []BatchTask{{ID: "old", Network: q.Network, From: from, State: "queued"}}
	if v := run(t, s, Command{Action: "view"}).(View); v.BatchBusy {
		t.Fatal("saved queue state alone resurrected an expired grant")
	}
	task := &s.vault.data.Batches[0]
	task.State, task.PendingHash = "stopped", "signed"
	s.vault.data.Payments = []Entry{{Network: q.Network, TaskID: task.ID, Activity: Activity{From: from, Hash: task.PendingHash}}}
	for _, tc := range []struct {
		state string
		busy  bool
	}{
		{"pending", true}, {"unverified", true}, {"expired", false}, {"failed", false}, {"confirmed", false},
	} {
		s.vault.data.Payments[0].State = tc.state
		if v := run(t, s, Command{Action: "summary-view"}).(View); v.BatchBusy != tc.busy {
			t.Fatalf("stopped task with %s receipt: busy = %t", tc.state, v.BatchBusy)
		}
	}
}

func TestTronBatchAddressOwnerPriority(t *testing.T) {
	s, q := quickFixture(t, "tron")
	from := s.vault.addresses.TRON
	live := BatchTask{ID: "running", Network: q.Network, From: from, Mode: "rent", State: "running"}
	lease := BatchTask{ID: "lease", Network: q.Network, From: from, Mode: "rent", State: "paused",
		RentalAddress: tierTestAddress(2), RentalAmount: "2", Rows: []BatchRow{{State: "energy", RentalHash: "paid"}}}
	signed := BatchTask{ID: "signed", Network: q.Network, From: from, State: "paused", PendingHash: "next"}
	s.vault.data.Batches = []BatchTask{live, lease, signed}
	s.vault.data.Payments = []Entry{{Network: q.Network, TaskID: signed.ID, Raw: []byte{1}, Activity: Activity{From: from, Hash: signed.PendingHash, State: "unknown"}}}
	s.runs = map[string]*batchRun{live.ID: {id: live.ID, node: node{Network: s.network}}}
	defer delete(s.runs, live.ID)
	check := func(owner, hash string) {
		t.Helper()
		v := run(t, s, Command{Action: "summary-view"}).(View)
		if !v.BatchBusy || v.BatchTaskID != owner || v.BatchReplayHash != hash || v.BatchRentalRestore != nil {
			t.Fatalf("unexpected owner %q, replay %q, restore %+v", v.BatchTaskID, v.BatchReplayHash, v.BatchRentalRestore)
		}
	}
	check(signed.ID, signed.PendingHash)
	q.Action, q.To, q.Amount = "set-rental", lease.RentalAddress, lease.RentalAmount
	rejects(t, s, q)
	s.vault.data.Batches = []BatchTask{live, lease}
	check(lease.ID, "")
	rejects(t, s, q)
	s.vault.data.Batches = []BatchTask{live}
	check(live.ID, "")
}

func TestTronBatchAddressRestorePreset(t *testing.T) {
	s, q := quickFixture(t, "tron")
	q.Action = "set-rental"
	old := RentalPreset{Address: tierTestAddress(1), Amount: "2"}
	changed := RentalPreset{Address: tierTestAddress(2), Amount: "3", Auto: true}
	tiers := []RentalTier{{65000, tierTestAddress(3), "1.5"}, {130000, tierTestAddress(4), "4"}}
	for _, tc := range []struct {
		name    string
		current *RentalPreset
		tiers   []RentalTier
		want    RentalPreset
	}{
		{"fixed cleared", nil, nil, old},
		{"fixed changed", &changed, nil, RentalPreset{Address: old.Address, Amount: old.Amount, Auto: true}},
		{"tiers cleared", nil, tiers, RentalPreset{Address: tiers[0].Address, Amount: tiers[0].Amount, Tiers: tiers}},
		{"tiers changed", &changed, tiers, RentalPreset{Address: changed.Address, Amount: changed.Amount, Auto: true, Tiers: tiers}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := BatchTask{ID: "paid", Network: q.Network, From: s.vault.addresses.TRON, Mode: "rent", State: "paused",
				RentalAddress: old.Address, RentalAmount: old.Amount, Tiers: tc.tiers, Rows: []BatchRow{{State: "energy", RentalHash: "paid"}}}
			if len(tc.tiers) > 0 {
				task.RentalAmount = "4"
				task.State = "running" // A reopened task with no grant.
			}
			s.vault.data.Batches = []BatchTask{task}
			s.vault.data.Rentals = map[string]RentalPreset{}
			if tc.current != nil {
				s.vault.data.Rentals[q.Network] = *tc.current
			}
			for _, action := range []string{"view", "summary-view"} {
				preset := run(t, s, Command{Action: action}).(View).BatchRentalRestore
				if preset == nil || preset.Address != tc.want.Address || preset.Amount != tc.want.Amount || preset.Auto != tc.want.Auto || !slices.Equal(preset.Tiers, tc.want.Tiers) {
					t.Fatalf("%s offered the wrong preset: %+v", action, preset)
				}
			}
			restore := q
			restore.To, restore.Amount, restore.Auto, restore.Tiers = tc.want.Address, tc.want.Amount, tc.want.Auto, tc.want.Tiers
			bad := restore
			bad.Auto = !restore.Auto
			rejects(t, s, bad)
			bad = restore
			bad.Amount = "9"
			rejects(t, s, bad)
			bad = restore
			bad.Tiers = tiers[:1]
			rejects(t, s, bad)
			v := run(t, s, restore).(View)
			if !v.BatchBusy || v.BatchRentalRestore != nil || !task.matchesRentalPreset(v.Rental) || len(s.vault.data.Payments) != 0 {
				t.Fatal("restoring the reviewed preset changed the lease or allowed a payment")
			}
			rejects(t, s, restore)
		})
	}
}

func TestTronBatchAddressQueueHandoff(t *testing.T) {
	s, q := quickFixture(t, "tron")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	to, err := s.vault.branches.at(1)
	if err != nil {
		t.Fatal(err)
	}
	q.Action, q.To, q.Amount = "set-rental", to.TRON, "2"
	run(t, s, q)
	s.vault.data.RouteID = "test-route"
	q = Command{Action: "batch-create", ID: q.ID, Network: q.Network, Number: 1, Name: "队列",
		Batch: &BatchInput{Mode: "rent", FeeLimit: "20", Rows: []BatchItem{{To: to.TRON, Amount: "1"}}}}
	one := run(t, s, q).(BatchTask)
	two := run(t, s, q).(BatchTask)
	s.client = &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		t.Error("queue advanced past another task's paid lease")
		return apiReply(nil, http.StatusBadRequest), nil
	})}
	// Hold the first worker before any RPC. Later grants use the ready link.
	start := func(task BatchTask) {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.link = blockedBatchLink{}
		if err := s.authorizeBatch(0, task, node{s.network, s.client}, Command{Action: "batch-start", PIN: testPIN, epoch: paymentEpoch.Load()}); err != nil {
			t.Fatal(err)
		}
		s.link = quickReady{}
	}
	start(one)
	if v := run(t, s, Command{Action: "summary-view"}).(View); !v.BatchBusy || v.BatchTaskID != one.ID {
		t.Fatal("missing live grant")
	}
	q.Action, q.TaskID, q.Revision, q.PIN = "batch-start", two.ID, two.Revision, testPIN
	if next := run(t, s, q).(BatchTask); next.State != "queued" {
		t.Fatal("second authorization was not queued")
	}
	s.mu.Lock()
	done := s.runs[two.ID].done
	paid := s.batchSnapshot(0)
	paid.Rows[0].State, paid.Rows[0].RentalHash = "energy", "paid"
	err = s.saveBatch(0, paid, nil)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	q.Action, q.TaskID = "batch-pause", one.ID
	paused := run(t, s, q).(BatchTask)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("queue blocked recovery of the paid lease")
	}
	q.Action = "batch-list"
	next := run(t, s, q).([]BatchTask)[0]
	if next.State != "paused" || next.Message != errTronBatchBusy.Error() {
		t.Fatalf("queued task bypassed the lease: %+v", next)
	}
	q.Action, q.TaskID, q.Revision = "batch-start", next.ID, next.Revision
	if _, err := s.Execute(t.Context(), q); err != errTronBatchBusy {
		t.Fatalf("new grant passed the outstanding lease: %v", err)
	}
	start(paused)
	q.Action, q.TaskID = "batch-stop", one.ID
	run(t, s, q)
	if v := run(t, s, Command{Action: "view"}).(View); v.BatchBusy {
		t.Fatal("orphaned queue grant still occupies the address")
	}
}

func TestTronBatchAddressAcrossOpenWallets(t *testing.T) {
	p := NewService(t.TempDir(), nil, nil)
	t.Cleanup(p.Close)
	view := func(q Command) View {
		t.Helper()
		v, err := p.Execute(t.Context(), q)
		if err != nil {
			t.Fatal(q.Action, err)
		}
		return v.(View)
	}
	load := Command{Action: "import", Password: testPassword, Words: publicWords, Name: "A"}
	view(load)
	owner := p.active
	load.Name, load.Extension = "B", "second"
	view(load)
	current := view(Command{Action: "network", Network: "tron"})
	// Model a matching payment address in an inactive wallet. The other
	// wallet's selected account and network are unrelated to its saved task.
	owner.mu.Lock()
	owner.vault.data.Batches = []BatchTask{{ID: "remote", Network: "tron", AccountIndex: 3, From: current.Addresses.TRON,
		State: "paused", Mode: "rent", Rows: []BatchRow{{State: "energy", RentalHash: "paid"}}}}
	owner.mu.Unlock()
	for _, action := range []string{"view", "summary-view"} {
		if v := view(Command{Action: action}); !v.BatchBusy || v.BatchTaskID != "" || v.BatchReplayHash != "" {
			t.Fatal("peer task must reserve the address without a link into the wrong wallet")
		}
	}
	for _, action := range []string{"check-payment-pin", "quote", "send", "retry", "batch-start", "batch-retry", "batch-renew", "quick-enable", "quote-rental", "clear-rental"} {
		if _, err := p.Execute(t.Context(), Command{Action: action, Network: "tron", Number: 1, ID: current.Open.ID, PaymentRevision: current.PaymentRevision}); err != errTronBatchBusy {
			t.Fatalf("%s bypassed the other wallet: %v", action, err)
		}
	}
	for _, network := range []string{"nile", "bsc"} {
		if v := view(Command{Action: "network", Network: network}); v.BatchBusy {
			t.Fatalf("unrelated network %s blocked", network)
		}
	}
	view(Command{Action: "network", Network: "tron"})
	if v := view(Command{Action: "add-account"}); v.BatchBusy {
		t.Fatal("unrelated child account blocked")
	}
	view(Command{Action: "clear-rental", Network: "tron", Number: 2, ID: current.Open.ID})
	if v := view(Command{Action: "select-account", Number: 1}); !v.BatchBusy {
		t.Fatal("switching accounts released the original reservation")
	}
	owner.mu.Lock()
	owner.vault.data.Batches[0].State = "stopped"
	owner.mu.Unlock()
	if v := view(Command{Action: "summary-view"}); v.BatchBusy {
		t.Fatal("peer reservation survived termination")
	}
}
