package wallet

import (
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestBatchRetryRechecksStoredFailureBeforeSigning(t *testing.T) {
	for _, scenario := range []string{"failed", "cleared before queue pause"} {
		t.Run(scenario, func(t *testing.T) {
			rpc := &directBatchRPC{failFirst: true}
			item := BatchItem{To: common.Address{9}.Hex(), Amount: "2.25"}
			s, original, q := rpc.create(t, "0.001", []BatchItem{item, item})
			run(t, s, q)
			failed := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
			first := failed.Rows[0].Hash
			if first == "" || failed.Rows[0].State != "failed" {
				t.Fatal("missing original failure")
			}
			if scenario == "failed" {
				q.Action = "batch-retry"
			} else {
				// 1.0.12 cleared identity as soon as the retry was authorized.
				// The fee reservation, attempts and journal entry survived.
				failed.Rows[0].State, failed.Rows[0].Hash, failed.Rows[0].Message = "waiting", "", ""
				s.mu.Lock()
				err := s.saveBatch(0, failed, nil)
				s.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
			waitRoute(t, s.link)
			restored := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
			rpc.mu.Lock()
			rpc.holdFirst = true
			rpc.mu.Unlock()
			q.Revision = restored.Revision
			run(t, s, q)
			blocked := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
			if !reflect.DeepEqual(blocked.Rows[0], restored.Rows[0]) || blocked.FeeUsed != failed.FeeUsed || blocked.Message == "" {
				t.Fatal("uncertain failure changed the original attempt or fees")
			}
			rpc.verifyPayments(t, original.From, item)

			rpc.mu.Lock()
			rpc.holdFirst, rpc.failFirst = false, false
			rpc.mu.Unlock()
			q.Revision = blocked.Revision
			run(t, s, q)
			checked := waitDirectBatch(t, s, q, func(task BatchTask) bool { return task.State == "paused" })
			if !reflect.DeepEqual(checked.Rows[1], original.Rows[1]) || checked.FeeUsed != failed.FeeUsed {
				t.Fatal("recheck changed the other identical row or spent additional fees")
			}
			if scenario == "failed" {
				if checked.Rows[0].State != "confirmed" || checked.Rows[0].Hash != first || checked.Rows[0].Attempts != 1 {
					t.Fatal("confirmed original was not reconciled")
				}
				s.mu.Lock()
				state := s.vault.data.Payments[0].State
				s.mu.Unlock()
				if state != "confirmed" {
					t.Fatal("journal was not reconciled with the task")
				}
			} else if !reflect.DeepEqual(checked.Rows[0], restored.Rows[0]) || checked.Message == "" {
				t.Fatal("matched a cleared transaction by recipient and amount")
			}
			rpc.verifyPayments(t, original.From, item)
		})
	}
}

func TestBatchRetryVerifiesDistinctFailedSteps(t *testing.T) {
	tsk := BatchTask{ID: "task", Network: "bsc", From: "sender", Rows: []BatchRow{
		{State: "failed", Hash: "group", ApprovalHash: "approval"},
		{State: "failed", Hash: "group", ApprovalHash: "approval"},
		{State: "failed", ApprovalHash: "other"},
	}}
	payment := func(hash string) Entry {
		return Entry{Network: tsk.Network, TaskID: tsk.ID, Activity: Activity{Hash: hash, From: tsk.From, State: "failed"}}
	}
	entries := []Entry{payment("earlier"), payment("group"), payment("other")}
	checks, err := tsk.retryChecks([]int{0, 1, 2}, entries)
	if err != nil || len(checks) != 3 || checks[0].Hash != "earlier" || checks[1].Hash != "group" || checks[2].Hash != "other" {
		t.Fatal("incorrect distribution checks", err)
	}
	entries[1].AccountIndex++
	if _, err = tsk.retryChecks([]int{0, 1}, entries); err == nil {
		t.Fatal("accepted another account's journal entry")
	}
	tsk.Network = "tron"
	tsk.Rows = []BatchRow{{State: "failed", RentalHash: "rent"}, {State: "failed", Hash: "token", RentalHash: "successful rent"}}
	checks, err = tsk.retryChecks([]int{0, 1}, []Entry{payment("rent"), payment("token")})
	if err != nil || len(checks) != 2 || checks[0].Hash != "rent" || checks[1].Hash != "token" {
		t.Fatal("incorrect rental checks", err)
	}
}
