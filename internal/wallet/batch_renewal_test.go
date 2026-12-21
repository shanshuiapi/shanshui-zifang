package wallet

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBatchRenewalRequiresUnspentLease(t *testing.T) {
	row := BatchRow{State: "energy", RentalHash: "rent", RentalAddress: "vendor", RentalAmount: "2"}
	task := BatchTask{ID: "task", State: "paused", Mode: "rent", From: "sender", Network: "tron", Revision: 5,
		Tiers: []RentalTier{{Energy: 65_000, Address: "vendor", Amount: "2"}}, Rows: []BatchRow{row}}
	q := Command{TaskID: task.ID, Revision: task.Revision, RentalHash: row.RentalHash}
	p := Entry{TaskID: task.ID, Network: task.Network, BatchFee: "0", Activity: Activity{
		From: task.From, To: row.RentalAddress, Amount: row.RentalAmount, State: "confirmed", Hash: row.RentalHash, Asset: "native"}}
	if a, err := task.renewalFor(q, []Entry{p}); err != nil || !a.matches(task, 0) {
		t.Fatal("confirmed tiered rent was not eligible", err)
	}
	pending := p
	pending.State = "unknown"
	wrongVendor := p
	wrongVendor.To = "another-vendor"
	signed := p
	signed.Asset, signed.Hash = tronUSDT.key(), "token"
	for _, entries := range [][]Entry{nil, {pending}, {wrongVendor}, {p, signed}} {
		if _, err := task.renewalFor(q, entries); err == nil {
			t.Fatal("incomplete or superseded rental accepted")
		}
	}
	task.Rows[0].Hash = signed.Hash
	if _, err := task.renewalFor(q, []Entry{p}); err == nil {
		t.Fatal("a row with an existing USDT signature accepted a new rental")
	}
}

func (l *tronTestLedger) testBatchRenewal(t *testing.T, connect Connect, n Network, to string) {
	t.Run("automatic replacement once per new rent", func(t *testing.T) { l.testAutoRenew(t, connect, n, to) })
	for _, scenario := range []string{"late replacement", "lost replacement reply and restart", "original delivered before approval", "conflicting energy reads", "temporary quota without delivery"} {
		t.Run(scenario, func(t *testing.T) {
			s, preset := l.session(t, connect, n)
			l.mu.Lock()
			l.rental.energyLimit = 0
			l.energyUsed = 64_285
			l.mu.Unlock()
			item := BatchItem{To: to, Amount: "15"}
			task := run(t, s, Command{Action: "batch-create", ID: preset.ID, Network: n.ID, Number: 1, Name: "补租核验",
				Batch: &BatchInput{Mode: "rent", FeeLimit: "20", Rows: []BatchItem{item}}}).(BatchTask)
			scope := Command{ID: preset.ID, Network: n.ID, Number: 1, TaskID: task.ID}
			start := scope
			start.Action, start.PIN, start.Amount, start.Revision = "batch-start", testPIN, task.FeeLimit, task.Revision
			run(t, s, start)
			active := waitDirectBatch(t, s, scope, func(current BatchTask) bool { return current.Rows[0].State == "energy" })
			pause := scope
			pause.Action, pause.Revision, pause.RentalHash = "batch-pause", active.Revision, active.Rows[0].RentalHash
			stale := pause
			stale.Revision--
			rejects(t, s, stale)
			paid := run(t, s, pause).(BatchTask)
			first := paid.Rows[0].RentalHash
			if first == "" || paid.PendingHash != "" || paid.RentalPaid != "2" || paid.FeePaid != "0.125" {
				t.Fatal("original rental was not settled")
			}
			// Model an old lease without sleeping for its delivery window.
			paidAt := time.Now().Add(-10 * time.Minute).UnixMilli()
			s.mu.Lock()
			err := s.vault.change(func(d *accountState) {
				row := &d.Batches[0].Rows[0]
				row.RentalPaidAt = paidAt
				if scenario == "late replacement" {
					row.RentalAddress, row.RentalAmount = "", "" // legacy fixed-price rental
				}
				d.Payments[0].At = paidAt
			})
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			deliver := func() {
				l.mu.Lock()
				l.rental.delegated, l.rental.energyLimit = 80_000_000, 150_000
				l.mu.Unlock()
			}
			restart := scenario == "lost replacement reply and restart"
			conflicting := scenario == "conflicting energy reads" || scenario == "temporary quota without delivery"
			originalReady := scenario == "original delivered before approval" || scenario == "conflicting energy reads"
			if originalReady || conflicting {
				deliver()
			}
			l.mu.Lock()
			if conflicting {
				l.rental.delegated, l.resourceReads = 0, 0
			}
			l.rental.dropReply = restart
			l.receipts = nil
			l.mu.Unlock()
			renew := start
			renew.Action, renew.Offset, renew.RentalHash, renew.Revision = "batch-renew", 0, first, paid.Revision
			if scenario == "late replacement" {
				wrong := renew
				wrong.Offset = 1
				rejects(t, s, wrong)
				wrong = renew
				wrong.RentalHash = "another"
				rejects(t, s, wrong)
				wrong = renew
				wrong.Revision--
				rejects(t, s, wrong)
				wrong = renew
				wrong.PIN = "000000"
				rejects(t, s, wrong)
				// Sufficient for rent alone, insufficient for rent and USDT.
				limited := renew
				limited.Amount = "1"
				run(t, s, limited)
				blocked := waitDirectBatch(t, s, scope, func(current BatchTask) bool { return current.State == "paused" })
				if attempts, _ := l.snapshot(); len(attempts) != 1 || blocked.Rows[0].RentalHash != first || !strings.Contains(blocked.Message, "超出预算") {
					t.Fatal("invalid or underfunded renewal displaced the original rent", blocked.Message)
				}
				renew.Revision = blocked.Revision
			}
			approved := run(t, s, renew).(BatchTask)
			if !strings.Contains(approved.Message, "重租一次") {
				t.Fatal("renewal was displayed as an ordinary continuation")
			}
			rejects(t, s, renew)
			if conflicting {
				// The first reading was sufficient but delivery was not verified.
				// Recheck after a temporary drop before charging any extra rent.
				waitDirectBatch(t, s, scope, func(current BatchTask) bool {
					l.mu.Lock()
					defer l.mu.Unlock()
					return current.RenewalPending && strings.Contains(current.Message, "账户能量已足") && l.resourceReads >= 2
				})
				l.mu.Lock()
				l.rental.energyLimit, l.resourceReads = 0, 0
				l.mu.Unlock()
				waitDirectBatch(t, s, scope, func(current BatchTask) bool {
					l.mu.Lock()
					defer l.mu.Unlock()
					return current.RenewalPending && l.resourceReads > 0 && strings.Contains(current.Message, "可用能量 0")
				})
				if originalReady {
					deliver()
				}
			}
			if restart {
				// The node accepted the signed replacement, but its broadcast
				// response never reached the wallet. Hide the receipt on reopen.
				pending := waitDirectBatch(t, s, scope, func(current BatchTask) bool {
					attempts, _ := l.snapshot()
					return current.State == "paused" || current.PendingHash != "" && len(attempts) >= 2
				})
				replacement := pending.PendingHash
				if replacement == "" || replacement == first || pending.PendingKind != "rental" || pending.Rows[0].RentalHash != replacement {
					t.Fatalf("replacement missing from journal: %s", pending.Message)
				}
				dir := s.vault.dir
				s.Close()
				l.mu.Lock()
				l.rental.holdReceipt, l.rental.dropReply = true, false
				l.mu.Unlock()
				s = NewSession(dir, connect)
				s.catalog = []Network{n}
				t.Cleanup(s.Close)
				run(t, s, Command{Action: "unlock", ID: scope.ID, Password: testPassword})
				waitRoute(t, s.link)
				check := scope
				check.Action = "batch-check"
				pending = run(t, s, check).(BatchTask)
				if pending.State != "paused" || pending.PendingHash != replacement || pending.RentalPaid != "2" || pending.FeeReserved != "0.267" {
					t.Fatal("unconfirmed replacement lost its reservation or charged rent twice")
				}
				start.Revision = pending.Revision
				rejects(t, s, start)
				renew.Revision, renew.RentalHash = pending.Revision, replacement
				rejects(t, s, renew)
				l.mu.Lock()
				l.rental.holdReceipt = false
				l.mu.Unlock()
				restored := run(t, s, check).(BatchTask)
				if restored.PendingHash != "" || restored.Rows[0].RentalHash != replacement || restored.Rows[0].State != "energy" {
					t.Fatal("failed to recover the exact replacement receipt")
				}
				renew.Revision, renew.RentalHash = restored.Revision, first
				rejects(t, s, renew)
				start.Revision = restored.Revision
				run(t, s, start)
			}
			if !originalReady {
				// Observe a zero-energy poll after replacement confirmation under both
				// the original renewal grant and an ordinary continuation.
				waiting := waitDirectBatch(t, s, scope, func(current BatchTask) bool {
					l.mu.Lock()
					defer l.mu.Unlock()
					return current.State == "paused" || len(l.rental.attempts) > 2 ||
						len(l.rental.attempts) == 2 && current.Rows[0].State == "energy" && l.resourceReads >= 1
				})
				row := waiting.Rows[0]
				if waiting.State != "running" || row.State != "energy" || row.RentalHash == first || row.Hash != "" || row.Attempts != 0 ||
					!slices.Equal(row.PreviousRentalHashes, []string{first}) || waiting.RentalPaid != "4" || waiting.FeePaid != "0.25" {
					t.Fatalf("replacement grant was reused or original costs were lost: %s %s", waiting.State, waiting.Message)
				}
				deliver()
			}
			completed := waitDirectBatch(t, s, scope, func(current BatchTask) bool {
				return current.State == "completed" || current.State == "paused"
			})
			attempts, receipts := l.snapshot()
			row := completed.Rows[0]
			if completed.State != "completed" || completed.PendingHash != "" || completed.FeeReview || completed.FeeReserved != "0" ||
				completed.FeeUsed != completed.FeePaid || row.BatchItem != item || !slices.Contains(receipts, first) {
				t.Fatalf("unexpected completion or missing original receipt check: %s %s", completed.State, completed.Message)
			}
			if originalReady {
				if row.RentalHash != first || len(row.PreviousRentalHashes) != 0 || completed.RentalPaid != "2" || completed.FeePaid != "0.355" {
					t.Fatal("charged extra rent despite delivery of the original lease")
				}
			} else {
				if len(attempts) != 3 || !slices.Equal(row.PreviousRentalHashes, []string{first}) || completed.RentalPaid != "4" || completed.FeePaid != "0.48" {
					t.Fatal("expected two rentals and exactly one USDT transfer with all fees settled")
				}
				attempts = attempts[1:]
			}
			checkTronBatchPayments(t, task, completed, attempts, receipts)
		})
	}
}

func (l *tronTestLedger) testAutoRenew(t *testing.T, connect Connect, n Network, to string) {
	s, preset := l.session(t, connect, n)
	l.mu.Lock()
	l.rental.energyLimit, l.energyUsed = 0, 64_285
	l.mu.Unlock()
	item := BatchItem{To: to, Amount: "15"}
	q := Command{Action: "batch-create", ID: preset.ID, Number: 1, Network: n.ID, Name: "自动补租",
		Batch: &BatchInput{Mode: "rent", FeeLimit: "80", Rows: []BatchItem{item}}}
	task := run(t, s, q).(BatchTask)
	q = Command{Action: "batch-start", ID: preset.ID, Number: 1, Network: n.ID, TaskID: task.ID, Revision: task.Revision, PIN: testPIN, AutoRenew: true}
	if !run(t, s, q).(BatchTask).AutoRenew {
		t.Fatal("the active grant must show its automatic renewal scope")
	}
	// Move only the review point. The real worker still has to see fresh
	// resource data, recheck the receipt, sign, journal and settle each hash.
	review := func(rent string) string {
		t.Helper()
		view := waitDirectBatch(t, s, q, func(v BatchTask) bool {
			return v.RentalPaid == rent && v.LeaseCheckUntil > 0 && strings.Contains(v.Message, "64285")
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.vault.data.Batches[0].AutoRenew || s.vault.data.Batches[0].RenewalPending || view.Rows[0].Hash != "" {
			t.Fatal("permission was persisted or USDT was signed without energy")
		}
		s.runs[task.ID].leaseUntil = time.Now().Add(-time.Second)
		return view.Rows[0].RentalHash
	}
	first := review("2")
	second := review("4")
	stillWaiting := waitDirectBatch(t, s, q, func(v BatchTask) bool {
		return strings.Contains(v.Message, "重新租用") || v.PendingHash != "" || v.State == "paused"
	})
	if attempts, _ := l.snapshot(); len(attempts) != 2 || first == second || stillWaiting.State != "running" || stillWaiting.RenewalPending {
		t.Fatal("a replacement armed another rent or expired the PIN grant", stillWaiting.Message)
	}
	l.mu.Lock()
	l.rental.energyLimit, l.rental.delegated = 70_000, 80_000_000
	l.mu.Unlock()
	done := waitDirectBatch(t, s, q, func(v BatchTask) bool { return v.State == "completed" || v.State == "paused" })
	attempts, receipts := l.snapshot()
	if done.AutoRenew || done.State != "completed" || done.RentalPaid != "4" || done.FeePaid != "0.48" || len(attempts) != 3 ||
		done.Rows[0].RentalHash != second || !slices.Equal(done.Rows[0].PreviousRentalHashes, []string{first}) {
		t.Fatal("late delivery did not settle the exact original row", done.Message)
	}
	checkTronBatchPayments(t, task, done, attempts[1:], receipts)
}
