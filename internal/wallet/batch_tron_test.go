package wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fbsobreira/gotron-sdk/pkg/address"
	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"google.golang.org/protobuf/proto"
)

// The autonomous worker may issue an RPC while the test is advancing delivery.
// All interactions with the server-side fixture in these subtests share its lock.
type tronTestLedger struct {
	mu            sync.Mutex
	rental        *rentalFixture
	receipts      []string
	resourceReads int
	energyUsed    int
	freeResources bool
}

func (l *tronTestLedger) snapshot() ([][]byte, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.rental.attempts), slices.Clone(l.receipts)
}

func (l *tronTestLedger) session(t *testing.T, connect Connect, n Network) (*Session, Command) {
	t.Helper()
	l.mu.Lock()
	*l.rental = rentalFixture{balance: 500_000_000, energyLimit: 40_000}
	l.receipts = nil
	l.energyUsed = 65_000
	l.freeResources = false
	l.mu.Unlock()
	s := NewSession(t.TempDir(), connect)
	s.catalog = []Network{n}
	t.Cleanup(s.Close)
	populate(t, s)
	q := Command{Action: "set-rental", ID: s.vault.account.ID, Number: 1, Network: n.ID, Amount: "2", Auto: true}
	q.To = address.Address(append([]byte{0x41}, bytes.Repeat([]byte{0x22}, 20)...)).String()
	run(t, s, q)
	return s, q
}

func (l *tronTestLedger) testPaired(t *testing.T, connect Connect, n Network, to string, quick bool) {
	s, q := l.session(t, connect, n)
	if quick {
		profile := s.quickProfile()
		profile.Contacts = []QuickContact{{Address: to, Name: "收款人", Trusted: true}}
		profile.Limits.AllowRental = true
		profile.Limits.RentalSingle, profile.Limits.RentalTotal = "2", "3"
		activate := q
		activate.Action, activate.PIN, activate.Quick = "quick-enable", testPIN, &QuickSettings{n.ID: profile}
		run(t, s, activate)
		standalone := q
		standalone.Action = "quote-rental"
		if quote := run(t, s, standalone).(Quote); quote.QuickAllowed || quote.QuickReason != "单独租用能量不在免密范围内" {
			t.Fatal("standalone rental must explain its PIN requirement")
		}
	}
	q.PaymentRevision = run(t, s, Command{Action: "view"}).(View).PaymentRevision
	ask := Command{Action: "quote", Network: n.ID, ID: q.ID, Number: q.Number, PaymentRevision: q.PaymentRevision, Asset: tronUSDT.key(), To: to, Amount: "1.25"}
	original := run(t, s, ask).(Quote)
	q.Action, q.Energy, q.QuoteID = "quote-rental", original.Tron.Energy, original.ID
	rent := run(t, s, q).(Quote)
	if rent.LinkedTransfer == nil || rent.LinkedTransfer.Intent != original.Intent || rent.QuickAllowed != quick || rent.QuickReason != "" {
		t.Fatal("rental quote did not preserve the reviewed transfer and authorization mode")
	}
	payment := Command{Action: "send", Network: n.ID, ID: q.ID, Number: q.Number, PaymentRevision: q.PaymentRevision, QuoteID: rent.ID, UseQuick: quick}
	if !quick {
		payment.PIN = testPIN
	}
	paid := run(t, s, payment).(View)
	if paid.WaitingRental == nil || paid.Transfer.State != "pending" {
		t.Fatal("rent not tracked")
	}
	rejects(t, s, payment)
	q.Action, q.Hash = "check-rental", paid.Transfer.Hash
	l.mu.Lock()
	l.rental.energyLimit = 130_000
	l.mu.Unlock()
	if run(t, s, q).(View).WaitingRental == nil {
		t.Fatal("available energy alone authorized a transfer")
	}
	l.mu.Lock()
	l.rental.delegated = 80_000_000
	l.mu.Unlock()
	settled := run(t, s, q).(View)
	if settled.WaitingRental != nil {
		t.Fatal("confirmed rent and delegation not recognized")
	}
	if q.PaymentRevision == "" || paid.PaymentRevision != q.PaymentRevision || settled.PaymentRevision != q.PaymentRevision {
		t.Fatal("rental settlement broke the payment revision")
	}
	ask.PaymentRevision = settled.PaymentRevision
	ask.RentalHash = q.Hash
	changed := ask
	changed.Amount = "2"
	mismatch := run(t, s, changed).(Quote)
	wantReason := ""
	if quick {
		wantReason = "沿用原租单的转账需要重新确认"
	}
	if mismatch.Authorized || mismatch.QuickAllowed || mismatch.QuickReason != wantReason {
		t.Fatal("paired grant followed a different amount")
	}
	rejects(t, s, Command{Action: "send", Network: n.ID, UsePaired: true, QuoteID: mismatch.ID})
	refreshed := run(t, s, ask).(Quote)
	if !refreshed.Authorized || refreshed.QuickAllowed || refreshed.QuickReason != "" {
		t.Fatal("exact reviewed payment did not receive its one-time grant")
	}
	send := Command{Action: "send", Network: n.ID, ID: q.ID, Number: q.Number, PaymentRevision: settled.PaymentRevision, QuoteID: refreshed.ID, UsePaired: true}
	result := run(t, s, send).(View)
	rejects(t, s, send)
	if result.Transfer.Asset != tronUSDT.key() || result.Transfer.State != "pending" || result.Transfer.Hash == paid.Transfer.Hash {
		t.Fatal("paired token transfer not submitted")
	}
	if quick && (result.Quick.Remaining != "48.75" || result.Quick.Used != "1.25" || result.Quick.RemainingRental != "1") {
		t.Fatal("paired transfer must consume its combined budget exactly once")
	}
	run(t, s, Command{Action: "sync", Network: n.ID})
	view := run(t, s, Command{Action: "view"}).(View)
	attempts, _ := l.snapshot()
	if len(attempts) != 2 || len(view.Payments) != 2 || view.Payments[0].State != "confirmed" || view.Payments[1].State != "confirmed" {
		t.Fatal("paired flow did not produce exactly two confirmed payments")
	}
	if quick {
		l.mu.Lock()
		l.rental.energyLimit = 40_000
		l.mu.Unlock()
		ask.RentalHash = ""
		next := run(t, s, ask).(Quote)
		q.Action, q.Hash, q.QuoteID = "quote-rental", "", next.ID
		over := run(t, s, q).(Quote)
		if over.QuickAllowed || over.QuickReason != "今日剩余免密租金额度仅 1 TRX" {
			t.Fatal("cumulative rental limit exceeded")
		}
		rejects(t, s, Command{Action: "send", Network: n.ID, QuoteID: over.ID, UseQuick: true})
		s.revokeQuick()
		expired := run(t, s, q).(Quote)
		if expired.QuickAllowed || expired.QuickReason != "" || expired.LinkedTransfer == nil || expired.LinkedTransfer.QuickAllowed || expired.LinkedTransfer.QuickReason != "" {
			t.Fatal("refreshed rental retained a quick decision from a revoked grant")
		}
		if !over.LinkedTransfer.QuickAllowed {
			t.Fatal("refresh mutated a previously returned quote")
		}
		if attempts, _ := l.snapshot(); len(attempts) != 2 {
			t.Fatal("over-budget rent reached broadcast")
		}
	}
}

func (l *tronTestLedger) testBatchRecovery(t *testing.T, connect Connect, n Network, to string) {
	s, preset := l.session(t, connect, n)
	scope := Command{ID: preset.ID, Network: n.ID, Number: preset.Number}
	dir := s.vault.dir
	l.mu.Lock()
	// Even a wallet with sufficient existing energy must rent once for each row.
	l.rental.energyLimit = 150_000
	l.freeResources = true
	l.rental.dropReply, l.rental.holdReceipt = true, true
	l.mu.Unlock()
	create := scope
	create.Action, create.Name = "batch-create", "两笔同额付款"
	item := BatchItem{To: to, Amount: "3"}
	create.Batch = &BatchInput{Mode: "rent", FeeLimit: "50", Rows: []BatchItem{item, item}}
	task := run(t, s, create).(BatchTask)
	if task.FeePaid != "0" || task.FeeReserved != "0" || task.RentalPaid != "0" || task.FeeUsed != "0" || task.FeeReview {
		t.Fatal("new batch did not start with zero fees and rent")
	}
	scope.TaskID = task.ID
	command := func(action string) Command {
		q := scope
		q.Action = action
		return q
	}
	start := func(task BatchTask) {
		t.Helper()
		q := command("batch-start")
		q.Revision, q.PIN = task.Revision, testPIN
		run(t, s, q)
		rejects(t, s, q)
	}
	wait := func(label string, ready func(BatchTask) bool) BatchTask {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		var current BatchTask
		for time.Now().Before(deadline) {
			tasks := run(t, s, command("batch-list")).([]BatchTask)
			if len(tasks) != 1 || tasks[0].ID != task.ID {
				t.Fatal("task missing after journal refresh")
			}
			current = tasks[0]
			if ready(current) {
				return current
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("waiting for %s, task %q %q, rows %q / %q", label, current.State, current.Message, current.Rows[0].State, current.Rows[1].State)
		return BatchTask{}
	}
	start(task)
	checking := wait("dropped first rent response", func(task BatchTask) bool {
		_, receipts := l.snapshot()
		return task.State == "paused" || slices.Contains(receipts, task.PendingHash)
	})
	if checking.State != "running" || checking.Expires == 0 {
		t.Fatalf("lost broadcast response ended the grant: %s", checking.Message)
	}
	interrupted := run(t, s, command("batch-pause")).(BatchTask)
	firstRent := interrupted.PendingHash
	if interrupted.State != "paused" || interrupted.Expires != 0 || firstRent == "" || interrupted.PendingKind != "rental" || interrupted.Rows[0].RentalHash != firstRent {
		t.Fatalf("first rent missing from recoverable task %q", interrupted.Message)
	}
	// Reopen after the old receipt window. Energy can arrive after the next
	// PIN approval, without a second rent or a change to the signed time.
	paidAt := time.Now().Add(-10 * time.Minute).UnixMilli()
	s.mu.Lock()
	err := s.vault.change(func(data *accountState) {
		data.Batches[0].Rows[0].RentalPaidAt = paidAt
		data.Payments[0].At = paidAt
	})
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = NewSession(dir, connect)
	s.catalog = []Network{n}
	t.Cleanup(s.Close)
	run(t, s, Command{Action: "unlock", ID: scope.ID, Password: testPassword})
	waitRoute(t, s.link)
	restored := run(t, s, command("batch-check")).(BatchTask)
	attempts, receipts := l.snapshot()
	if restored.State != "paused" || restored.PendingHash != firstRent || len(attempts) != 1 || !slices.Contains(receipts, firstRent) {
		t.Fatal("reopen must check the original rent before any new payment")
	}
	if restored.FeePaid != "0" || restored.RentalPaid != "0" || restored.FeeReserved != "0.267" || restored.FeeUsed != restored.FeeReserved {
		t.Fatalf("pending rent after reopening: paid %s, reserved %s, used %s, rent %s", restored.FeePaid, restored.FeeReserved, restored.FeeUsed, restored.RentalPaid)
	}
	retry := command("batch-retry")
	retry.PIN, retry.Revision = testPIN, restored.Revision
	rejects(t, s, retry)
	resume := retry
	resume.Action = "batch-start"
	rejects(t, s, resume)
	l.mu.Lock()
	// Keep losing broadcast replies, including the rent for the next row.
	l.rental.holdReceipt = false
	l.rental.energyLimit = 0
	l.energyUsed = 64_285
	l.mu.Unlock()
	restored = run(t, s, command("batch-check")).(BatchTask)
	if restored.PendingHash != "" || restored.Rows[0].RentalHash != firstRent || restored.Rows[0].State != "energy" {
		t.Fatal("original rental receipt not resolved")
	}
	if restored.State != "paused" || restored.Expires != 0 || restored.Rows[0].Hash != "" {
		t.Fatal("manual receipt check must leave the paid lease paused for a new grant")
	}
	if restored.FeePaid != "0" || restored.RentalPaid != "2" || restored.FeeReserved != "0" || restored.FeeUsed != "0" {
		t.Fatal("confirmed zero-fee rental failed to release its bandwidth reservation")
	}
	start(restored)
	waitingForEnergy := wait("resumed paid order with zero energy", func(task BatchTask) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return task.State == "paused" || l.resourceReads >= 2
	})
	if waitingForEnergy.State != "running" || waitingForEnergy.Rows[0].State != "energy" || waitingForEnergy.Rows[0].RentalPaidAt != paidAt {
		t.Fatalf("resume lost the paid order or stopped polling: %s %s", waitingForEnergy.State, waitingForEnergy.Message)
	}
	if attempts, _ := l.snapshot(); len(attempts) != 1 {
		t.Fatal("signed again while the original lease was waiting for energy")
	}
	l.mu.Lock()
	l.rental.delegated = 80_000_000
	l.rental.energyLimit = 150_000
	l.mu.Unlock()
	// Let the second row complete a real resource check while the first lease's
	// stake and energy still remain. This exercises the worker's waiting branch.
	waiting := wait("second fresh delegation", func(task BatchTask) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return task.Rows[1].State == "energy" && l.resourceReads >= 3
	})
	if waiting.Rows[0].State != "confirmed" || waiting.Rows[0].RentalHash != firstRent || waiting.Rows[1].RentalBase != 80_000_000 || waiting.Rows[1].Hash != "" {
		t.Fatal("old delegated energy was reused for another payment")
	}
	if attempts, _ := l.snapshot(); len(attempts) != 3 {
		t.Fatal("second row should only have paid rent")
	}
	l.mu.Lock()
	l.rental.delegated += 80_000_000
	l.mu.Unlock()
	completed := wait("both token receipts", func(task BatchTask) bool { return task.State == "completed" })
	attempts, receipts = l.snapshot()
	if completed.PendingHash != "" || completed.Rows[0].RentalHash != firstRent || completed.Rows[0].RentalPaidAt != paidAt || completed.Rows[0].Hash == completed.Rows[1].Hash || completed.Rows[0].RentalHash == completed.Rows[1].RentalHash {
		t.Fatal("unexpected number or identity of signed batch transfers")
	}
	if completed.FeePaid != "0" || completed.FeeReserved != "0" || completed.FeeUsed != "0" || completed.RentalPaid != "4" || completed.FeeReview {
		t.Fatal("resource-covered payments retained fee reservations or lost rental payments")
	}
	checkTronBatchPayments(t, task, completed, attempts, receipts)
	retry.Revision = completed.Revision
	rejects(t, s, retry)
}

func checkTronBatchPayments(t *testing.T, task, completed BatchTask, attempts [][]byte, receipts []string) {
	t.Helper()
	if len(attempts) != 2*len(task.Rows) || len(completed.Rows) != len(task.Rows) {
		t.Fatalf("got %d signatures for %d planned rows and %d final rows", len(attempts), len(task.Rows), len(completed.Rows))
	}
	for i, raw := range attempts {
		var tx core.Transaction
		if proto.Unmarshal(raw, &tx) != nil || tx.RawData == nil || len(tx.RawData.Contract) != 1 {
			t.Fatal("invalid signed transaction")
		}
		row := completed.Rows[i/2]
		expectedHash, kind := row.RentalHash, core.Transaction_Contract_TransferContract
		if i%2 == 1 {
			expectedHash, kind = row.Hash, core.Transaction_Contract_TriggerSmartContract
		}
		if i%2 == 0 {
			var rent core.TransferContract
			if tx.RawData.Contract[0].Parameter.UnmarshalTo(&rent) != nil || address.Address(rent.ToAddress).String() != task.RentalAddress || rent.Amount != 2_000_000 {
				t.Fatalf("wrong rental address or amount at index %d", i)
			}
		} else {
			var transfer core.TriggerSmartContract
			payee, err := address.Base58ToAddress(task.Rows[i/2].To)
			if err != nil {
				t.Fatal(err)
			}
			amount, err := parseAmount(task.Rows[i/2].Amount, tronUSDT.Decimals)
			if err != nil {
				t.Fatal(err)
			}
			want := abiCall("a9059cbb", payee[1:], amount.Bytes())
			if tx.RawData.Contract[0].Parameter.UnmarshalTo(&transfer) != nil || address.Address(transfer.ContractAddress).String() != tronUSDT.Contract || !bytes.Equal(transfer.Data, want) {
				t.Fatalf("wrong token transfer at index %d", i)
			}
		}
		data, err := proto.Marshal(tx.RawData)
		digest := sha256.Sum256(data)
		if err != nil || hex.EncodeToString(digest[:]) != expectedHash || tx.RawData.Contract[0].Type != kind || row.State != "confirmed" || row.Attempts != 1 || !slices.Contains(receipts, expectedHash) {
			t.Fatalf("unexpected payment order, receipt or attempts at index %d", i)
		}
	}
}

// Start from a confirmed pair of signed transactions in the 1.0.13 journal.
// The second row needs more energy than the old remaining budget permits.
func (l *tronTestLedger) testLegacyBatchFees(t *testing.T, connect Connect, n Network, to string) {
	s, preset := l.session(t, connect, n)
	dir := s.vault.dir
	q := Command{Action: "batch-create", ID: preset.ID, Network: n.ID, Number: 1, Name: "三笔租用付款"}
	q.Batch = &BatchInput{Mode: "rent", FeeLimit: "20", Rows: []BatchItem{{To: to, Amount: "1"}, {To: to, Amount: "2"}, {To: to, Amount: "3"}}}
	task := run(t, s, q).(BatchTask)
	l.mu.Lock()
	l.rental.energyLimit = 150_000
	l.energyUsed = 64_285
	l.mu.Unlock()
	c := node{n, s.client}
	pay := func(a Asset, dest, amount string) (Entry, string) {
		t.Helper()
		units, err := parseAmount(amount, a.Decimals)
		if err != nil {
			t.Fatal(err)
		}
		d, err := c.tronDraft(t.Context(), Intent{n.ID, a.key(), task.From, dest, amount}, a, units, false)
		if err != nil {
			t.Fatal(err)
		}
		wire, hash, err := s.sign(d, c, testPIN)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.broadcast(t.Context(), wire, hash); err != nil {
			t.Fatal(err)
		}
		entry := Entry{
			Activity: Activity{From: task.From, To: dest, Asset: a.key(), Amount: amount, Hash: hash, State: "confirmed", At: nowMS()},
			Network:  n.ID, TaskID: task.ID, AccountIndex: task.AccountIndex, Expires: d.txExpires,
		}
		return entry, d.FeeCeiling
	}
	task.Rows = slices.Clone(task.Rows)
	row := &task.Rows[0]
	rent, rentCeiling := pay(n.native(), task.RentalAddress, task.RentalAmount)
	payment, tokenCeiling := pay(tronUSDT, row.To, row.Amount)
	if rentCeiling != "0.267" || tokenCeiling != "8.0592" {
		t.Fatalf("unexpected 1.0.13 ceilings: %s + %s", rentCeiling, tokenCeiling)
	}
	row.State, row.Attempts, row.Hash, row.Fee = "confirmed", 1, payment.Hash, tokenCeiling
	row.RentalHash, row.RentalAddress, row.RentalAmount, row.RentalPaidAt = rent.Hash, rent.To, rent.Amount, rent.At
	task.State, task.Revision, task.FeeUsed = "paused", 7, "8.3262"
	// These omitempty fields must be absent in the encrypted 1.0.13 journal.
	task.FeePaid, task.FeeReserved, task.RentalPaid = "", "", ""
	if err := s.vault.change(func(data *accountState) {
		data.Batches[0] = task
		data.Payments = []Entry{rent, payment}
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	l.mu.Lock()
	l.rental.delegated = 80_000_000
	l.energyUsed = 100_000
	l.receipts = nil
	l.mu.Unlock()
	s = NewSession(dir, connect)
	s.catalog = []Network{n}
	t.Cleanup(s.Close)
	run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
	waitRoute(t, s.link)
	q.Action, q.TaskID, q.Batch = "batch-list", task.ID, nil
	restored := run(t, s, q).([]BatchTask)[0]
	if !restored.FeeReview || restored.FeePaid != "0" || restored.RentalPaid != "2" || restored.FeeReserved != "8.3262" || restored.FeeUsed != "8.3262" {
		t.Fatalf("legacy fees before review: paid %s, reserved %s, used %s, rent %s, review %t", restored.FeePaid, restored.FeeReserved, restored.FeeUsed, restored.RentalPaid, restored.FeeReview)
	}
	q.Action = "batch-estimate"
	quote := run(t, s, q).(batchEstimate)
	if quote.Energy != 100_000 || quote.Fee != "12.612 TRX" {
		t.Fatalf("expected the next combined ceiling to exceed the old 11.6738 TRX balance, got %+v", quote)
	}
	if attempts, receipts := l.snapshot(); len(attempts) != 2 || len(receipts) != 0 {
		t.Fatal("listing or estimating the restored task touched its original transactions")
	}
	q.Action, q.PIN, q.Revision = "batch-start", testPIN, restored.Revision
	run(t, s, q)
	for _, index := range []int{1, 2} {
		current := waitDirectBatch(t, s, q, func(task BatchTask) bool {
			return task.Rows[index].RentalHash != "" || task.State == "paused"
		})
		if current.State == "paused" {
			t.Fatalf("row %d stopped at %s TRX: %s", index+1, current.FeeUsed, current.Message)
		}
		_, receipts := l.snapshot()
		if current.FeeReview || !slices.Contains(receipts, rent.Hash) || !slices.Contains(receipts, payment.Hash) {
			t.Fatal("a new rent was signed before both original fees were checked by hash")
		}
		l.mu.Lock()
		l.rental.delegated += 80_000_000
		l.mu.Unlock()
	}
	completed := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "completed" || task.State == "paused" })
	attempts, receipts := l.snapshot()
	if completed.State != "completed" || completed.FeeLimit != "20" || completed.Rows[0].RentalHash != rent.Hash || completed.Rows[0].Hash != payment.Hash {
		t.Fatalf("legacy resume changed the limit or original payments: state %s, limit %s, first row %+v", completed.State, completed.FeeLimit, completed.Rows[0])
	}
	checkTronBatchPayments(t, task, completed, attempts, receipts)
	// Three pairs, each with 125,000 SUN on the rent and 230,000 SUN on USDT.
	if completed.FeeReview || completed.FeeReserved != "0" || completed.FeePaid != "1.065" || completed.FeeUsed != "1.065" || completed.RentalPaid != "6" {
		t.Fatalf("final fees: paid %s, reserved %s, used %s, rent %s, review %t", completed.FeePaid, completed.FeeReserved, completed.FeeUsed, completed.RentalPaid, completed.FeeReview)
	}
}
