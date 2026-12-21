package wallet

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// Step the worker directly so each failed read can be checked before the
// next poll. Only the chain ID and the original rent hash may be queried.
func TestTRONBatchReceiptRecovery(t *testing.T) {
	s, q := quickFixture(t, "tron")
	s.link = quickReady{}
	p := Entry{
		Activity: Activity{Hash: "rent", From: s.vault.addresses.TRON, State: "unknown", Asset: "native", Amount: "2", At: nowMS()},
		Network:  q.Network, TaskID: "task", Raw: []byte{1},
	}
	q.TaskID = p.TaskID
	task := BatchTask{
		ID: p.TaskID, From: p.From, Network: p.Network, Mode: "rent", State: "running",
		FeeUsed: "0.267", FeeReserved: "0.267", FeePaid: "0", RentalPaid: "0",
		PendingHash: p.Hash, PendingKind: "rental", PendingRows: []int{0},
		Rows: []BatchRow{{State: "renting", RentalHash: p.Hash}},
	}
	var receipt func() *http.Response
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/jsonrpc" || req.URL.Host == "tron-evm-rpc.publicnode.com" {
			return apiReply(map[string]string{"result": "0x2b6653dc"}, http.StatusOK), nil
		}
		var request struct{ Value string }
		if req.URL.Path != "/walletsolidity/gettransactioninfobyid" || json.NewDecoder(req.Body).Decode(&request) != nil || request.Value != p.Hash {
			t.Errorf("unexpected request %s %s", req.URL.Path, request.Value)
			return apiReply(nil, http.StatusBadRequest), nil
		}
		return receipt(), nil
	})}
	unavailable := func() *http.Response { return apiReply(nil, http.StatusServiceUnavailable) }
	confirmed := func() *http.Response {
		return apiReply(map[string]any{"id": p.Hash, "blockNumber": 42, "fee": 125000}, http.StatusOK)
	}
	for _, scenario := range []string{"recovered", "monitor confirmed", "api changed", "unavailable", "wrong hash", "not found", "not yet visible", "batch-stop", "expired", "locked"} {
		t.Run(scenario, func(t *testing.T) {
			if err := s.vault.change(func(d *accountState) {
				d.Batches = []BatchTask{task}
				d.Payments = []Entry{p}
			}); err != nil {
				t.Fatal(err)
			}
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			r := &batchRun{
				id: task.ID, epoch: paymentEpoch.Load(), node: node{s.network, s.client}, link: s.link,
				expires: time.Now().Add(time.Minute), cancel: func() {}, key: key, allowed: []int{0},
			}
			s.runs = map[string]*batchRun{task.ID: r}
			t.Cleanup(func() { s.endBatch(task.ID) })
			pending := func() {
				t.Helper()
				current := s.batchSnapshot(0)
				if current.PendingHash != p.Hash || current.Rows[0].State != "renting" || current.FeeReserved != "0.267" || len(s.vault.data.Payments[0].Raw) == 0 {
					t.Fatalf("lost the pending rent or fee reservation: %+v", current)
				}
			}
			receipt = unavailable
			if delay, err := s.batchTick(t.Context(), r); err != nil || delay != 3*time.Second {
				t.Fatalf("transient failure ended polling: %v %v", delay, err)
			}
			pending()
			receipt = func() *http.Response {
				switch scenario {
				case "api changed":
					s.mu.Lock()
					s.updateBatchAPI(s.configuredNetwork(networks[2], walletAPIConfig{Provider: publicNodeProvider}))
					s.mu.Unlock()
					return confirmed()
				case "monitor confirmed":
					w := scanWork{c: r.node, key: q.Network}
					scan := scanResult{changes: map[string]string{p.Hash: "confirmed"}, batchFees: map[string]string{p.Hash: "0.125"}}
					if err := s.saveScan(w, scan); err != nil {
						t.Fatal(err)
					}
					return unavailable()
				case "unavailable":
					return unavailable()
				case "wrong hash":
					return apiReply(map[string]any{"id": "another", "blockNumber": 42}, http.StatusOK)
				case "not found":
					return apiReply(nil, http.StatusNotFound)
				case "not yet visible":
					return apiReply(struct{}{}, http.StatusOK)
				case "batch-stop":
					stop := q
					stop.Action = scenario
					run(t, s, stop)
				case "expired":
					r.expires = time.Now().Add(-time.Second)
				case "locked":
					InvalidatePaymentGrants()
				}
				return confirmed()
			}
			if scenario == "unavailable" {
				for _, seconds := range []time.Duration{6, 12, 24, 30, 30} {
					if delay, err := s.batchTick(t.Context(), r); err != nil || delay != seconds*time.Second {
						t.Fatalf("expected %ds delay, got %v %v", seconds, delay, err)
					}
					pending()
				}
				s.vault.data.Payments[0].At = time.Now().Add(-3 * time.Minute).UnixMilli()
			}
			delay, err := s.batchTick(t.Context(), r)
			if scenario == "api changed" {
				if err != nil || delay != 0 {
					t.Fatalf("API edit paused a live grant: %s %v", delay, err)
				}
				pending()
				receipt = confirmed
				delay, err = s.batchTick(t.Context(), r)
				if r.node.api.provider != publicNodeProvider {
					t.Fatal("old endpoint survived API edit")
				}
			}
			switch scenario {
			case "recovered", "monitor confirmed", "api changed":
				got := s.batchSnapshot(0)
				if err != nil || delay != 0 || got.State != "running" || got.PendingHash != "" || got.Rows[0].State != "energy" || got.FeePaid != "0.125" || got.RentalPaid != "2" {
					t.Fatalf("rent did not settle under the original grant: %+v %v", got, err)
				}
			case "not yet visible":
				if delay != 3*time.Second || err != nil {
					t.Fatalf("empty solidity receipt stopped normal polling: %v %v", delay, err)
				}
				pending()
			case "unavailable", "wrong hash", "not found":
				if delay >= 0 || err == nil {
					t.Fatal("continued despite a persistent failure or conflicting receipt")
				}
				pending()
			default:
				if delay >= 0 || err != nil {
					t.Fatalf("worker did not exit on revocation: %v %v", delay, err)
				}
				pending()
			}
		})
	}
}

func TestTRONStoppedBatchExpiry(t *testing.T) {
	s, q := quickFixture(t, "tron")
	s.link = quickReady{}
	q.Action, q.TaskID = "batch-check", "stopped"
	expires := nowMS() - 1000
	head := expires
	var receipt any = struct{}{}
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, http.StatusOK), nil
		case "/walletsolidity/gettransactioninfobyid":
			return apiReply(receipt, http.StatusOK), nil
		case "/walletsolidity/getnowblock":
			return apiReply(map[string]any{
				"blockID":      "0000000000000001000000000000000000000000000000000000000000000000",
				"block_header": map[string]any{"raw_data": map[string]any{"number": 1, "timestamp": head}},
			}, http.StatusOK), nil
		default:
			t.Fatalf("unexpected RPC %s", req.URL.Path)
			return nil, nil
		}
	})}
	from := s.vault.addresses.TRON
	s.vault.data.Batches = []BatchTask{{
		ID: q.TaskID, From: from, Network: q.Network, State: "stopped", Mode: "rent", FeeUsed: "0.2",
		PendingHash: "rent", PendingKind: "rental", PendingRows: []int{0},
		Rows: []BatchRow{{State: "renting", RentalHash: "rent"}},
	}}
	s.vault.data.Payments = []Entry{{
		Activity: Activity{Hash: "rent", From: from, Asset: "native", Amount: "2", State: "unknown"},
		Network:  q.Network, TaskID: q.TaskID, Raw: []byte{1},
	}}
	check := func(want string, busy bool) {
		t.Helper()
		task := run(t, s, q).(BatchTask)
		payment := s.vault.data.Payments[0]
		view := run(t, s, Command{Action: "summary-view"}).(View)
		if task.PendingExpired != (want == "expired") || task.State != "stopped" || task.PendingHash != payment.Hash || payment.State != want || payment.needsReceipt() != busy || view.BatchBusy != busy {
			t.Fatalf("check left task %s, hash %q, payment %s, busy %t", task.State, task.PendingHash, payment.State, view.BatchBusy)
		}
	}
	check("unknown", true) // Legacy entry with no expiry.
	s.vault.data.Payments[0].Expires = expires
	check("unknown", true) // Confirmed head has not passed expiry.
	head++
	s.vault.data.Payments[0].State = "unverified"
	rejects(t, s, q)
	if !run(t, s, Command{Action: "view"}).(View).BatchBusy {
		t.Fatal("conflicting receipt was treated as expiry")
	}
	s.vault.data.Payments[0].State = "unknown"
	check("expired", false)
	check("expired", false)
	restart := q
	restart.Action = "batch-start"
	rejects(t, s, restart)
	receipt = map[string]any{"id": "rent", "blockNumber": 42, "fee": 125000}
	late := run(t, s, q).(BatchTask)
	if late.State != "stopped" || late.PendingHash != "" || late.RentalPaid != "2" || s.vault.data.Payments[0].State != "confirmed" {
		t.Fatal("late receipt did not settle the original stopped task")
	}
}

func TestTRONBatchPaidLeaseReadBackoff(t *testing.T) {
	s, _ := quickFixture(t, "tron")
	// Drive consecutive provider responses synchronously, without waiting
	// out the shared 429 cooldown between independent status codes.
	s.network.requests = nil
	s.link = quickReady{}
	from := s.vault.addresses.TRON
	row := BatchRow{BatchItem: BatchItem{To: from, Amount: "1"}, State: "energy", RentalHash: "rent", RentalPaidAt: nowMS()}
	task := BatchTask{ID: "task", Mode: "rent", Network: "tron", From: from, State: "running", FeePaid: "0", Rows: []BatchRow{row}}
	if err := s.vault.change(func(d *accountState) {
		d.Batches = []BatchTask{task}
		d.Payments = []Entry{{TaskID: task.ID, Network: task.Network, Activity: Activity{From: from, State: "confirmed", Hash: row.RentalHash, Asset: "native", Amount: "2"}, BatchFee: "0"}}
	}); err != nil {
		t.Fatal(err)
	}
	status := http.StatusTooManyRequests
	probes := 0
	missing := false
	s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/jsonrpc":
			return apiReply(map[string]string{"result": "0x2b6653dc"}, http.StatusOK), nil
		case "/wallet/getaccount":
			return apiReply(map[string]string{"address": from}, http.StatusOK), nil
		case "/wallet/getnowblock":
			return apiReply(map[string]any{"blockID": "0000000000000001000000000000000000000000000000000000000000000000", "block_header": map[string]any{"raw_data": map[string]any{"number": 1, "timestamp": nowMS()}}}, http.StatusOK), nil
		case "/wallet/triggerconstantcontract":
			if status != http.StatusTooManyRequests || s.vault.data.Batches[0].Rows[0].State != "waiting" {
				t.Fatal("simulated a paid row with no usable energy")
			}
			return apiReply(nil, status), nil
		case "/wallet/getaccountresource":
			probes++
			if missing {
				return apiReply(struct{}{}, http.StatusOK), nil
			}
			if status == http.StatusOK {
				return apiReply(map[string]int64{"freeNetLimit": 600}, status), nil
			}
			return apiReply(nil, status), nil
		default:
			t.Fatalf("unexpected request while checking paid lease: %s", req.URL.Path)
			return nil, nil
		}
	})}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r := &batchRun{id: task.ID, epoch: paymentEpoch.Load(), node: node{s.network, s.client}, link: s.link,
		expires: time.Now().Add(time.Minute), cancel: func() {}, key: key, allowed: []int{0}}
	s.runs = map[string]*batchRun{task.ID: r}
	if delay, err := s.batchTick(t.Context(), r); err != nil || delay != 30*time.Second {
		t.Fatalf("paid lease failed to wait through rate limit: %v %v", delay, err)
	}
	firstWindow := r.leaseUntil
	for _, status = range []int{http.StatusForbidden, http.StatusUnauthorized} {
		var denied archiveUnavailable
		if delay, err := s.batchTick(t.Context(), r); delay >= 0 || !errors.As(err, &denied) || interruptedNodeRequest(err) {
			t.Fatalf("permission error was retried or lost its archive classification: %d %v %v", status, delay, err)
		}
	}
	status = http.StatusTooManyRequests
	for _, paidAt := range []int64{time.Now().Add(-10 * time.Minute).UnixMilli(), 0} {
		s.vault.data.Batches[0].Rows[0].RentalPaidAt = paidAt
		if delay, err := s.batchTick(t.Context(), r); err != nil || delay != 30*time.Second {
			t.Fatalf("old lease stopped on a temporary rate limit: %v %v", delay, err)
		}
	}
	r.expires = time.Now().Add(10 * time.Second)
	if delay, err := s.batchTick(t.Context(), r); err != nil || delay <= 0 || delay > 10*time.Second {
		t.Fatalf("retry exceeded remaining grant: %v %v", delay, err)
	}
	r.expires = time.Now().Add(-time.Second)
	if delay, err := s.batchTick(t.Context(), r); delay >= 0 || err != nil {
		t.Fatal("expired grant continued checking the lease")
	}
	r.expires = time.Now().Add(30 * time.Minute)
	status = http.StatusOK
	if delay, err := s.batchTick(t.Context(), r); delay != 5*time.Second || err != nil || r.leaseUntil != firstWindow {
		t.Fatal("zero energy or a retry reset the lease observation window", delay, err)
	}
	if s.batchView(0, nil).LeaseCheckUntil != firstWindow.UnixMilli() || s.vault.data.Batches[0].LeaseCheckUntil != 0 {
		t.Fatal("the lease deadline must only appear on the live view")
	}
	before := probes
	r.leaseUntil = time.Now().Add(-time.Second)
	if delay, err := s.batchTick(t.Context(), r); delay <= 0 || err != nil || probes != before+1 || r.renewal != nil {
		t.Fatal("ordinary resume must keep checking without extra rent after the review point", delay, err)
	}
	if view := s.batchView(0, nil); view.LeaseCheckUntil != 0 || !strings.Contains(view.Message, "可用能量 0") || view.State != "running" {
		t.Fatal("old paid lease does not show the current resource state", view.Message)
	}
	// Opting in on a later resume covers subsequent new rents only.
	r.autoRenew = true
	if delay, err := s.batchTick(t.Context(), r); delay <= 0 || err != nil || r.renewal != nil {
		t.Fatal("ordinary resume inherited permission for the already-paid lease", delay, err)
	}
	// A failed read across the review point cannot trigger a new signature.
	r.autoRentHash = row.RentalHash
	status = http.StatusTooManyRequests
	if delay, err := s.batchTick(t.Context(), r); delay != 30*time.Second || err != nil || r.renewal != nil || !r.lastShort.IsZero() {
		t.Fatal("throttling became evidence of a shortage", delay, err)
	}
	status = http.StatusOK
	missing = true
	for range 2 {
		if delay, err := s.batchTick(t.Context(), r); delay <= 0 || err != nil || r.renewal != nil || !strings.Contains(s.batchView(0, nil).Message, "节点缺少") {
			t.Fatal("empty responses were treated as zero energy or an expired grant", delay, err)
		}
	}
	missing = false
	if delay, err := s.batchTick(t.Context(), r); delay <= 0 || err != nil || r.renewal != nil {
		t.Fatal("a single valid response after an outage was sufficient to renew", delay, err)
	}
	r.observeLease(BatchRow{RentalHash: "other"})
	if left := time.Until(r.leaseUntil); left < 179*time.Second || left > 3*time.Minute {
		t.Fatal("replacement did not get a fresh observation window")
	}
	status = http.StatusTooManyRequests
	s.vault.data.Batches[0].Rows[0] = BatchRow{BatchItem: row.BatchItem, State: "waiting"}
	for range 2 {
		if delay, err := s.batchTick(t.Context(), r); delay != 30*time.Second || err != nil || len(s.vault.data.Payments) != 1 {
			t.Fatal("temporary read error on a new row paused the batch or signed a transaction", delay, err)
		}
	}
	if delay, err := s.batchTick(t.Context(), r); delay >= 0 || err == nil || len(s.vault.data.Payments) != 1 {
		t.Fatal("an unpaid row inherited recovery or produced another signature")
	}
}
