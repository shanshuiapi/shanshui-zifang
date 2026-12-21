package wallet

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestTRONBatchLeaseEstimateAfterRestart(t *testing.T) {
	now := time.Now()
	for _, paidAt := range []int64{0, now.Add(-time.Minute).UnixMilli(), now.Add(time.Hour).UnixMilli()} {
		r := &batchRun{}
		r.observeLease(BatchRow{RentalHash: "old", RentalPaidAt: paidAt, RentalEnergy: 65_000})
		if r.minimumEnergy() != 0 {
			t.Fatal("stale or missing payment time blocked a fresh simulation")
		}
	}
}

// Count the requests issued by the normal batch worker. Deliver the rental
// before its first receipt so that delays and retries do not affect the count.
func (l *tronTestLedger) testBatchTraffic(t *testing.T, connect Connect, n Network, to string) {
	s, preset := l.session(t, connect, n)
	l.mu.Lock()
	l.rental.energyLimit, l.energyUsed = 0, 64_285
	l.mu.Unlock()
	client := s.client.Transport
	calls := map[string]int{}
	s.client.Transport = testAPITransport(func(req *http.Request) (*http.Response, error) {
		resp, err := client.RoundTrip(req)
		l.mu.Lock()
		defer l.mu.Unlock()
		calls[req.URL.Path]++
		if req.URL.Path == "/wallet/broadcasthex" && len(l.rental.attempts) == 1 {
			l.rental.energyLimit, l.rental.delegated = 70_000, 80_000_000
		}
		return resp, err
	})
	create := Command{Action: "batch-create", ID: preset.ID, Number: 1, Network: n.ID, Name: "单笔请求计数",
		Batch: &BatchInput{Mode: "rent", FeeLimit: "80", Rows: []BatchItem{{To: to, Amount: "15"}}}}
	task := run(t, s, create).(BatchTask)
	start := Command{Action: "batch-start", ID: preset.ID, Number: 1, Network: n.ID, TaskID: task.ID, Revision: task.Revision, PIN: testPIN}
	run(t, s, start)
	done := waitDirectBatch(t, s, start, func(v BatchTask) bool { return v.State == "completed" || v.State == "paused" })
	attempts, receipts := l.snapshot()
	checkTronBatchPayments(t, task, done, attempts, receipts)
	// Chain, receipt and broadcast checks remain mandatory. Prepare both fee
	// ceilings from one set of parameters, then re-read after the rental.
	want := map[string]int{
		"/jsonrpc": 4, "/wallet/broadcasthex": 2, "/walletsolidity/gettransactioninfobyid": 2,
		"/wallet/getaccount": 3, "/wallet/getnowblock": 2, "/wallet/getchainparameters": 2,
		"/wallet/triggerconstantcontract": 4, "/wallet/getaccountresource": 3,
	}
	total := 0
	for path, count := range calls {
		if count != want[path] {
			t.Fatalf("unexpected request count for %s: %d", path, count)
		}
		total += count
	}
	if total != 22 {
		t.Fatalf("missing requests: %v", calls)
	}
	t.Logf("confirmed one USDT transfer and its rental using %d HTTP requests", total)

	// Replay the read-only waiting step without advancing the journal. Even
	// if the original estimate is higher, a later cheaper simulation can pay.
	row := &done.Rows[0]
	row.State, row.Hash, row.RentalPaidAt = "energy", "", nowMS()
	r := &batchRun{node: node{n, s.client}}
	r.observeLease(*row)
	l.mu.Lock()
	l.rental.energyLimit = 2_000
	l.mu.Unlock()
	clear(calls)
	if err := r.node.verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, err := r.node.batchLeasePlan(t.Context(), done, 0, r.minimumEnergy())
	var short batchEnergyShortfall
	if plan != nil || !errors.As(err, &short) || short.available != 1_000 || short.required != 64_285 || short.simulated ||
		len(calls) != 2 || calls["/jsonrpc"] != 1 || calls["/wallet/getaccountresource"] != 1 {
		t.Fatalf("low-energy poll: %v, calls=%v", err, calls)
	}
	l.mu.Lock()
	l.rental.energyLimit, l.energyUsed = 35_000, 32_000
	l.mu.Unlock()
	r.nextEnergyQuote = time.Now().Add(-time.Second)
	plan, err = r.node.batchLeasePlan(t.Context(), done, 0, r.minimumEnergy())
	if err != nil || plan == nil || plan.kind != "payment" || plan.d.Tron.Energy != 32_000 || calls["/wallet/triggerconstantcontract"] != 2 {
		t.Fatalf("fresh simulation could not lower the requirement: %v", err)
	}

	// The provider withdraws an old delegation between the quote and the
	// final account read. No replacement is safe from that stale snapshot.
	l.mu.Lock()
	l.rental.energyLimit = 0
	l.mu.Unlock()
	reads := 0
	intercept := testAPITransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/wallet/getaccountresource" {
			reads++
			if reads == 2 {
				l.mu.Lock()
				l.rental.delegated = 0
				l.mu.Unlock()
			}
		}
		return client.RoundTrip(req)
	})
	c := node{n, &http.Client{Transport: intercept}}
	a := batchRenewal{index: 0}
	if plan, err := a.replacement(t.Context(), c, done); plan != nil || !errors.Is(err, errBatchStakeChanged) {
		t.Fatalf("renewal missed the delegation change: %v", err)
	}
}
