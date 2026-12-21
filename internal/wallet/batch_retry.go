package wallet

import (
	"cmp"
	"context"
	"errors"
	"time"
)

// A failed token payment may also have a successful rental or approval.
// Only the last step that failed authorizes a fresh attempt.
func (row BatchRow) failureHash() string {
	return cmp.Or(row.Hash, row.RentalHash, row.ApprovalHash)
}

func (t BatchTask) retryChecks(allowed []int, payments []Entry) ([]Entry, error) {
	required := make(map[string]bool)
	cleared := false
	for _, index := range allowed {
		row := t.Rows[index]
		if row.State == "failed" {
			required[row.failureHash()] = true
		} else if row.Attempts > 0 || t.Mode == "rent" && row.RentalHash == "" && row.Fee != "" {
			// 1.0.12 cleared row hashes before a queued retry actually signed.
			// The journal still holds each failed transaction, including rent.
			cleared = true
		}
	}
	if len(required) == 0 && !cleared {
		return nil, nil
	}
	// Earlier attempts may share a recipient or rental provider and no longer
	// appear on a row. Recheck every failed step in this task before retrying.
	var checks []Entry
	for _, p := range payments {
		if p.TaskID != t.ID || p.Network != t.Network || p.AccountIndex != t.AccountIndex || p.From != t.From || p.Hash == "" || p.State != "failed" {
			continue
		}
		if p.Distribution != nil && p.Distribution.Kind == distributionRevoke {
			continue
		}
		checks = append(checks, p)
		delete(required, p.Hash)
	}
	if len(required) > 0 || len(checks) == 0 {
		return nil, errors.New("缺少原失败交易记录，请核对任务明细")
	}
	return checks, nil
}

// Check one transaction per tick, outside the session lock. A distribution
// shares one receipt across all of its rows. Finish all checks before signing.
func (s *Session) checkBatchFailure(ctx context.Context, r *batchRun, i int, t BatchTask) (time.Duration, error) {
	p := r.recheck[0]
	state, err := r.node.receipt(ctx, &p)
	if err != nil {
		if r.node.canSwitchRPC(err) {
			return 0, nil
		}
		return -1, err
	}
	if state == "failed" {
		previous := r.recheck[0].BatchFee
		if p.BatchFee != previous && p.BatchFee != "" {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
				return -1, nil
			}
			if previous != "" {
				return -1, s.disputeBatchFee(i, t, p)
			}
			if err := s.saveBatchFees(i, t, []Entry{p}); err != nil {
				return -1, err
			}
		}
		r.recheck = r.recheck[1:]
		return 0, nil
	}
	if state != "confirmed" {
		return -1, errors.New("原交易未能核实为失败，已暂停重试，请核对原回执")
	}
	// Correct a stale failure only when the stored hash links it to the exact
	// rows. Matching by recipient and amount would conflate identical rows.
	for j, row := range t.Rows {
		if row.State == "failed" && row.failureHash() == p.Hash {
			t.PendingRows = append(t.PendingRows, j)
		}
	}
	if len(t.PendingRows) == 0 {
		return -1, errors.New("旧任务中有原交易已确认，无法定位原明细，请核对交易记录")
	}
	t.PendingHash, t.PendingKind = p.Hash, "payment"
	if p.Distribution != nil {
		t.PendingKind = p.Distribution.Kind
	} else if p.Asset == "native" {
		t.PendingKind = "rental"
	}
	t.State, t.Expires, t.Message = "paused", 0, "原交易已确认，已更新明细，请核对后继续"
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
		return -1, nil
	}
	return -1, s.applyBatchReceipt(i, t, p, state)
}
