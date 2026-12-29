package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Record what the signed bytes actually pay. The fixture resolves only the
// reserved test hostname through the existing local SOCKS route.
type directBatchRPC struct {
	mu                    sync.Mutex
	sent                  []*types.Transaction
	holdFirst             bool
	omitStatus            bool
	failFirst, failSecond bool
	estimating, proceed   chan struct{}
	secondSigned, reply   chan struct{}
	firstReceipt          chan struct{}
}

func (f *directBatchRPC) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		var value any
		switch req.Method {
		case "eth_chainId":
			value = "0x38"
		case "eth_getBalance":
			value = "0x3635c9adc5dea00000"
		case "eth_call":
			value = common.HexToHash("0x3635c9adc5dea00000").Hex()
		case "eth_gasPrice":
			value = "0x3b9aca00"
		case "eth_estimateGas":
			if len(f.sent) == 1 && f.estimating != nil {
				close(f.estimating)
				select {
				case <-f.proceed:
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Second):
					t.Error("account switch took too long")
					return
				}
			}
			value = "0xc350" // 50,000 gas at 1 gwei, plus the wallet's 20% margin.
		case "eth_getTransactionCount":
			value = hexutil.EncodeUint64(uint64(len(f.sent)))
			if string(req.Params[1]) == `"finalized"` && f.holdFirst {
				value = "0x0"
			}
		case "eth_getBlockByNumber":
			value = map[string]string{"number": "0x20"}
		case "eth_sendRawTransaction":
			var encoded string
			if err := json.Unmarshal(req.Params[0], &encoded); err != nil {
				t.Error(err)
				return
			}
			wire, err := hexutil.Decode(encoded)
			if err != nil {
				t.Error(err)
				return
			}
			var tx types.Transaction
			if err := tx.UnmarshalBinary(wire); err != nil {
				t.Error(err)
				return
			}
			if tx.Nonce() != uint64(len(f.sent)) || tx.To() == nil || *tx.To() != common.HexToAddress(bscUSDT.Contract) || tx.Value().Sign() != 0 || len(tx.Data()) != 68 {
				t.Error("unexpected BSC token payment")
				return
			}
			f.sent = append(f.sent, &tx)
			if len(f.sent) == 1 && f.holdFirst {
				http.Error(w, "response lost", http.StatusServiceUnavailable)
				return
			}
			if len(f.sent) == 2 && f.secondSigned != nil {
				close(f.secondSigned)
				select {
				case <-f.reply:
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Second):
					t.Error("task was not paused during broadcast")
					return
				}
			}
			value = tx.Hash().Hex()
		case "eth_getTransactionReceipt":
			var hash string
			if err := json.Unmarshal(req.Params[0], &hash); err != nil {
				t.Error(err)
				return
			}
			i := slices.IndexFunc(f.sent, func(tx *types.Transaction) bool { return tx.Hash().Hex() == hash })
			if i < 0 {
				t.Error("receipt requested for an unknown transaction")
				return
			}
			if i == 0 && f.holdFirst {
				select {
				case f.firstReceipt <- struct{}{}:
				default:
				}
				break
			}
			tx := f.sent[i]
			owner, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), tx)
			if err != nil {
				t.Error(err)
				return
			}
			event := map[string]any{
				"address": bscUSDT.Contract, "transactionHash": hash, "logIndex": "0x0",
				"topics": []string{"0x" + transferTopic, common.BytesToHash(owner.Bytes()).Hex(), hexutil.Encode(tx.Data()[4:36])},
				"data":   hexutil.Encode(tx.Data()[36:]),
			}
			receipt := map[string]any{"transactionHash": hash, "blockNumber": "0x10", "status": "0x1", "logs": []any{event}}
			if i == 0 && f.failFirst || i == 1 && f.failSecond {
				receipt["status"] = "0x0"
				delete(receipt, "logs")
			}
			if f.omitStatus {
				delete(receipt, "status")
			}
			value = receipt
		default:
			t.Errorf("unexpected direct-payment RPC %s", req.Method)
			return
		}
		emit(w, map[string]any{"jsonrpc": "2.0", "id": 1, "result": value})
	}
}

func (f *directBatchRPC) verifyPayments(t *testing.T, owner string, expected ...BatchItem) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) != len(expected) {
		t.Fatalf("broadcast %d transactions, want %d", len(f.sent), len(expected))
	}
	for i, tx := range f.sent {
		signer, err := types.Sender(types.LatestSignerForChainID(big.NewInt(56)), tx)
		if err != nil || signer.Hex() != owner {
			t.Fatalf("unexpected payer or chain for transaction %d", i)
		}
		amount, err := parseAmount(expected[i].Amount, bscUSDT.Decimals)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(tx.Data(), abiCall("a9059cbb", common.HexToAddress(expected[i].To).Bytes(), amount.Bytes())) {
			t.Fatalf("wrong transfer at index %d", i)
		}
	}
}

func (f *directBatchRPC) create(t *testing.T, fee string, rows []BatchItem) (*Session, BatchTask, Command) {
	t.Helper()
	m, _, eth := fixtureClient(t, f.handler(t))
	bsc := Network{ID: "bsc", ChainID: 56, Native: "BNB", Assets: []Asset{nativeAsset("BNB", 18), bscUSDT}, rpc: eth.rpc}
	s := NewSession(t.TempDir(), bridge(m))
	t.Cleanup(s.Close)
	s.catalog = []Network{bsc, eth}
	populate(t, s)
	q := Command{Action: "batch-create", ID: s.vault.account.ID, Network: "bsc", Number: 1, Name: "本地逐笔付款", Batch: &BatchInput{Mode: "direct", FeeLimit: fee, Rows: rows}}
	task := run(t, s, q).(BatchTask)
	return s, task, Command{epoch: paymentEpoch.Load(), Action: "batch-start", ID: q.ID, Network: q.Network, Number: 1, TaskID: task.ID, Revision: task.Revision, PIN: testPIN}
}

func waitDirectBatch(t *testing.T, s *Session, q Command, ready func(BatchTask) bool) BatchTask {
	t.Helper()
	q.Action, q.PIN = "batch-list", ""
	deadline := time.Now().Add(15 * time.Second)
	for {
		tasks := run(t, s, q).([]BatchTask)
		index := slices.IndexFunc(tasks, func(task BatchTask) bool { return task.ID == q.TaskID })
		if index < 0 {
			t.Fatal("created batch missing")
		}
		task := tasks[index]
		if ready(task) {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch did not reach expected state, got %s %s", task.State, task.Message)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBatchDirectRecoveryAndRetryOnlyFailedRows(t *testing.T) {
	f := &directBatchRPC{
		holdFirst: true, failSecond: true,
		firstReceipt: make(chan struct{}, 1),
		estimating:   make(chan struct{}), proceed: make(chan struct{}),
		secondSigned: make(chan struct{}), reply: make(chan struct{}),
	}
	rows := []BatchItem{{To: common.Address{3}.Hex(), Amount: "1.25"}, {To: common.Address{4}.Hex(), Amount: "2"}, {To: common.Address{5}.Hex(), Amount: "3"}}
	s, created, q := f.create(t, "0.001", rows)
	run(t, s, q)
	rejects(t, s, q)
	// A lost broadcast response must start checking the original hash. Pause
	// that read-only recovery explicitly to exercise close and reopen.
	select {
	case <-f.firstReceipt:
	case <-time.After(8 * time.Second):
		t.Fatal("lost broadcast response did not trigger receipt verification")
	}
	pause := q
	pause.Action, pause.PIN = "batch-pause", ""
	paused := run(t, s, pause).(BatchTask)
	first := paused.PendingHash
	if first == "" || paused.Rows[0].Hash != first || paused.Rows[0].State != "sending" {
		t.Fatal("lost original pending transaction")
	}
	f.verifyPayments(t, created.From, rows[0])
	s.Close()
	reopened := NewSession(s.vault.dir, s.connect)
	reopened.catalog = s.catalog
	s = reopened
	t.Cleanup(s.Close)
	run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
	waitRoute(t, s.link)
	check := q
	check.Action, check.PIN = "batch-check", ""
	restored := run(t, s, check).(BatchTask)
	if restored.PendingHash != first || restored.Expires != 0 {
		t.Fatal("reopen lost the original hash or retained a payment grant")
	}
	q.Revision = restored.Revision
	rejects(t, s, q)
	retry := q
	retry.Action = "batch-retry"
	rejects(t, s, retry)
	f.mu.Lock()
	f.holdFirst = false
	f.mu.Unlock()
	restored = run(t, s, check).(BatchTask)
	if restored.PendingHash != "" || restored.Rows[0].Hash != first || restored.Rows[0].State != "confirmed" {
		t.Fatal("could not reconcile the original payment")
	}
	q.Revision = restored.Revision
	run(t, s, q)
	// Change the active UI context between the worker's estimate and its signature.
	select {
	case <-f.estimating:
	case <-time.After(8 * time.Second):
		t.Fatal("second estimate never reached the fixture")
	}
	run(t, s, Command{Action: "add-account"})
	rejects(t, s, check)
	if got := run(t, s, Command{Action: "batch-list", ID: q.ID, Number: 2, Network: "bsc"}).([]BatchTask); len(got) != 0 {
		t.Fatal("task visible from another account")
	}
	run(t, s, Command{Action: "network", Network: "ethereum"})
	if got := run(t, s, Command{Action: "batch-list", ID: q.ID, Number: 2, Network: "ethereum"}).([]BatchTask); len(got) != 0 {
		t.Fatal("task visible from another network")
	}
	close(f.proceed)
	select {
	case <-f.secondSigned:
	case <-time.After(8 * time.Second):
		t.Fatal("payment paused or switched to an unrelated network")
	}
	run(t, s, Command{Action: "select-account", Number: 1})
	rejects(t, s, check)
	run(t, s, Command{Action: "network", Network: "bsc"})
	interrupted := run(t, s, pause).(BatchTask)
	close(f.reply)
	if interrupted.State != "paused" || interrupted.PendingHash == "" || interrupted.PendingHash != interrupted.Rows[1].Hash {
		t.Fatal("pausing during broadcast lost the second transaction")
	}
	failed := run(t, s, check).(BatchTask)
	if failed.PendingHash != "" || failed.Rows[1].State != "failed" || failed.Rows[2].State != "waiting" {
		t.Fatal("failed receipt did not preserve untouched rows")
	}
	f.verifyPayments(t, created.From, rows[0], rows[1])
	retry.Revision = failed.Revision
	run(t, s, retry)
	partial := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "partial" || task.State == "paused" })
	if partial.Rows[0].Hash != first || partial.Rows[0].Attempts != 1 || partial.Rows[1].Attempts != 2 || partial.Rows[1].State != "confirmed" || partial.Rows[2].State != "waiting" {
		t.Fatal("failure retry included a completed or untouched item")
	}
	f.verifyPayments(t, created.From, rows[0], rows[1], rows[1])
	q.Revision = partial.Revision
	run(t, s, q)
	finished := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "completed" })
	q.Revision = finished.Revision
	rejects(t, s, q)
	f.verifyPayments(t, created.From, rows[0], rows[1], rows[1], rows[2])
}

func batchRPCMethod(t *testing.T, req *http.Request) string {
	t.Helper()
	body, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var call struct{ Method string }
	if err := json.NewDecoder(body).Decode(&call); err != nil {
		t.Fatal(err)
	}
	return call.Method
}

func TestBatchDirectInterruptedReads(t *testing.T) {
	f := &directBatchRPC{holdFirst: true}
	item := BatchItem{To: common.Address{3}.Hex(), Amount: "1.25"}
	s, task, _ := f.create(t, "0.001", []BatchItem{item})
	key, err := s.paymentKey(false, testPIN)
	if err != nil {
		t.Fatal(err)
	}
	// Step the worker through a throttled quote, a lost broadcast response,
	// and an unavailable receipt without waiting on wall-clock timers.
	r := &batchRun{id: task.ID, epoch: paymentEpoch.Load(), node: node{s.network, s.client}, link: s.link,
		expires: time.Now().Add(time.Minute), cancel: func() {}, key: key, allowed: []int{0}}
	s.runs = map[string]*batchRun{task.ID: r}
	r.node.requests = nil
	fixture := s.client.Transport
	calls := map[string]int{}
	s.client.Transport = testAPITransport(func(req *http.Request) (*http.Response, error) {
		method := batchRPCMethod(t, req)
		calls[method]++
		if method == "eth_estimateGas" && calls[method] == 1 {
			return apiReply(nil, http.StatusTooManyRequests), nil
		}
		if method == "eth_getTransactionReceipt" && calls[method] == 1 {
			return nil, context.DeadlineExceeded
		}
		return fixture.RoundTrip(req)
	})
	step := func() time.Duration {
		t.Helper()
		delay, err := s.batchTick(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		return delay
	}
	if delay := step(); delay < 29*time.Second || delay > 30*time.Second || len(s.vault.data.Payments) != 0 {
		t.Fatal("throttled estimate signed a payment or ignored backoff", delay)
	}
	if step() <= 0 || calls["eth_call"] != 2 || calls["eth_estimateGas"] != 2 {
		t.Fatal("interrupted quote was not rebuilt", calls)
	}
	original := s.batchSnapshot(0)
	if original.PendingHash == "" || original.PendingHash != original.Rows[0].Hash {
		t.Fatal("missing original transaction")
	}
	if step() <= 0 {
		t.Fatal("receipt timeout stopped polling")
	}
	if step() != 3*time.Second || !reflect.DeepEqual(s.batchSnapshot(0), original) {
		t.Fatal("receipt timeout or empty result changed the journaled task")
	}
	f.mu.Lock()
	f.holdFirst = false
	f.mu.Unlock()
	step()
	result := s.batchSnapshot(0)
	if result.State != "completed" || result.Rows[0].Hash != original.PendingHash || result.FeeUsed != original.FeeUsed ||
		len(s.vault.data.Payments) != 1 || calls["eth_sendRawTransaction"] != 1 || calls["eth_getTransactionReceipt"] != 3 {
		t.Fatal("original payment did not settle exactly once", calls)
	}
	f.verifyPayments(t, task.From, item)
}

func TestBatchDirectReadRetryBounds(t *testing.T) {
	var s Session
	r := &batchRun{node: node{Network: Network{ID: "bsc"}}}
	deadline := time.Now().Add(time.Minute)
	for _, cause := range []error{context.Canceled, errAPIDailyLimit, archiveUnavailable{errors.New("forbidden")}, errors.New("wrong chain")} {
		if delay, err := r.retryDraft(cause); delay >= 0 || err != cause {
			t.Fatalf("unexpected quote retry for %v", cause)
		}
		if delay, err := r.retryRead(deadline, cause); delay >= 0 || err != cause {
			t.Fatalf("unexpected receipt retry for %v", cause)
		}
	}
	temporary := nodeTransportError{error: context.DeadlineExceeded}
	if delay, err := r.retryRead(time.Now().Add(-time.Second), temporary); delay >= 0 || err == nil {
		t.Fatal("retried beyond the receipt window")
	}
	limited := apiRetryError{error: nodeTransportError{error: errAPIRateLimit, throttled: true}, until: time.Now().Add(12 * time.Second)}
	if delay, err := r.retryRead(deadline, limited); delay < 11*time.Second || delay > 12*time.Second || err != nil {
		t.Fatal("did not respect the failing service's retry interval", delay, err)
	}
	if delay, err := r.retryRead(time.Now().Add(2*time.Second), limited); delay <= 0 || delay > 2*time.Second || err != nil {
		t.Fatal("service cooldown extended the receipt window", delay, err)
	}
	for _, want := range []time.Duration{3 * time.Second, 6 * time.Second, -1} {
		if delay, err := s.retryBatchPlan(r, time.Time{}, temporary); delay != want || (err != nil) != (want < 0) {
			t.Fatal("incorrect BSC quote retry bound", delay, err)
		}
	}
}

func TestBatchReceiptPollingIntervals(t *testing.T) {
	for _, tc := range []struct{ age, seconds time.Duration }{{2, 3}, {14, 3}, {15, 6}, {44, 6}, {45, 10}, {160, 10}} {
		if delay := batchReceiptDelay(tc.age * time.Second); delay != tc.seconds*time.Second {
			t.Errorf("receipt delay for age %ds: %v", tc.age, delay)
		}
	}
}

func TestBatchDirectFeeLimitRequiresFreshAuthorization(t *testing.T) {
	f := &directBatchRPC{}
	rows := []BatchItem{{To: common.Address{7}.Hex(), Amount: "1"}, {To: common.Address{8}.Hex(), Amount: "2"}}
	s, created, q := f.create(t, "0.00006", rows)
	run(t, s, q)
	paused := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
	if paused.FeeUsed != "0.00006" || paused.Rows[0].State != "confirmed" || paused.Rows[1].Hash != "" {
		t.Fatalf("budget did not stop before signing the second payment: %s", paused.Message)
	}
	f.verifyPayments(t, created.From, rows[0])
	q.Revision, q.Amount = paused.Revision, "0.00006"
	rejects(t, s, q)
	q.Amount, q.PIN = "0.00012", "000000"
	rejects(t, s, q)
	before := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
	if before.FeeLimit != created.FeeLimit || before.Revision != paused.Revision {
		t.Fatal("unauthorized budget persisted")
	}
	f.verifyPayments(t, created.From, rows[0])
	q.PIN = testPIN
	run(t, s, q)
	finished := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "completed" })
	if finished.FeeLimit != q.Amount || finished.FeeUsed != q.Amount || finished.Rows[0].Hash != paused.Rows[0].Hash {
		t.Fatal("new authorization changed earlier payment or lost fee reservations")
	}
	f.verifyPayments(t, created.From, rows...)
}

func TestBatchCancelledRetryPreservesFailuresUntilEachSignature(t *testing.T) {
	f := &directBatchRPC{failFirst: true, failSecond: true}
	rows := []BatchItem{{To: common.Address{1}.Hex(), Amount: "1"}, {To: common.Address{2}.Hex(), Amount: "2"}}
	s, original, q := f.create(t, "0.001", rows)
	run(t, s, q)
	one := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
	q.Revision = one.Revision
	run(t, s, q)
	failed := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "partial" })
	for _, row := range failed.Rows {
		if row.State != "failed" || row.Hash == "" || row.Attempts != 1 {
			t.Fatal("expected two original failures")
		}
	}

	// Queue the retry behind another task that cannot reach its node.
	create := Command{Action: "batch-create", ID: q.ID, Network: q.Network, Number: 1, Name: "队首", Batch: &BatchInput{Mode: "direct", FeeLimit: "0.001", Rows: rows[:1]}}
	head := run(t, s, create).(BatchTask)
	s.mu.Lock()
	live := s.link
	s.link = blockedBatchLink{live}
	err := s.authorizeBatch(s.batchIndex(head.ID), head, node{s.network, s.client}, q)
	s.link = live
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	q.Action, q.Revision = "batch-retry", failed.Revision
	queued := run(t, s, q).(BatchTask)
	if queued.State != "queued" || !reflect.DeepEqual(queued.Rows, failed.Rows) {
		t.Fatal("grant erased an unsigned failure")
	}
	pause := q
	pause.Action = "batch-pause"
	run(t, s, pause)
	s.Close()
	run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
	waitRoute(t, s.link)
	restored := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
	if !reflect.DeepEqual(restored.Rows, failed.Rows) {
		t.Fatal("cancelled retry lost original hashes or failure states on reopen")
	}
	f.verifyPayments(t, original.From, rows...)
	q.Revision = restored.Revision
	run(t, s, q)
	first := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.Rows[0].State == "sending" })
	if !reflect.DeepEqual(first.Rows[1], failed.Rows[1]) {
		t.Fatal("first signature cleared another row's failure")
	}
	done := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "completed" })
	if done.Rows[0].Attempts != 2 || done.Rows[1].Attempts != 2 {
		t.Fatal("retry did not finish both failed payments exactly once")
	}
	f.verifyPayments(t, original.From, rows[0], rows[1], rows[0], rows[1])
}
