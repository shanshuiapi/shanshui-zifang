package wallet

import (
	"context"
	"errors"
	"slices"
)

var errBatchLeaseChanged = errors.New("租单或任务进度已变化，请重新核对当前明细")

// A second rent is a separate one-use permission. A normal resume, a later
// row and a reopened wallet can never inherit it from the task journal.
type batchRenewal struct {
	index    int
	rent     Entry
	resample bool
}

func (t BatchTask) matchesLease(q Command) bool {
	if t.Mode != "rent" || t.Network != "tron" || t.Revision != q.Revision || t.ID != q.TaskID ||
		t.PendingHash != "" || t.PendingKind != "" || len(t.PendingRows) != 0 || t.FeeReview || q.RentalHash == "" || q.Offset >= uint32(len(t.Rows)) {
		return false
	}
	row := t.Rows[q.Offset]
	if row.State != "energy" || row.Hash != "" || row.RentalHash != q.RentalHash {
		return false
	}
	for i, other := range t.Rows {
		if i == int(q.Offset) {
			continue
		}
		waiting := i > int(q.Offset) && other.State == "waiting" && other.Hash == "" && other.RentalHash == ""
		if other.RentalHash == q.RentalHash || (!waiting && other.State != "confirmed" && other.State != "failed") {
			return false
		}
	}
	return true
}

func (t BatchTask) renewalFor(q Command, payments []Entry) (*batchRenewal, error) {
	if t.State != "paused" || !t.matchesLease(q) {
		return nil, errBatchLeaseChanged
	}
	return t.checkedRenewal(int(q.Offset), payments)
}

func (t BatchTask) checkedRenewal(index int, payments []Entry) (*batchRenewal, error) {
	row := t.Rows[index]
	if t.Mode != "rent" || t.Network != "tron" || t.PendingHash != "" || t.PendingKind != "" || len(t.PendingRows) != 0 || t.FeeReview ||
		row.State != "energy" || row.RentalHash == "" || row.Hash != "" {
		return nil, errBatchLeaseChanged
	}
	address, amount := row.RentalAddress, row.RentalAmount
	if len(t.Tiers) == 0 {
		if address == "" && amount == "" {
			address, amount = t.RentalAddress, t.RentalAmount
		}
		if address != t.RentalAddress || amount != t.RentalAmount {
			return nil, errBatchLeaseChanged
		}
	} else if !slices.ContainsFunc(t.Tiers, func(tier RentalTier) bool {
		return tier.Address == address && tier.Amount == amount
	}) {
		return nil, errBatchLeaseChanged
	}
	// The journal is append-only. A later signature for this task would
	// make it unsafe to replace this row's lease, even for identical payees.
	for j := len(payments) - 1; j >= 0; j-- {
		p := payments[j]
		if !t.ownsPayment(&p) {
			continue
		}
		if p.Hash != row.RentalHash || p.State != "confirmed" || p.Asset != "native" ||
			p.To != address || p.Amount != amount || p.BatchFee == "" || slices.Contains(row.PreviousRentalHashes, p.Hash) {
			return nil, errBatchLeaseChanged
		}
		return &batchRenewal{index: index, rent: p}, nil
	}
	return nil, errors.New("找不到原租金付款记录，请先核验原交易")
}

func (a *batchRenewal) matches(t BatchTask, index int) bool {
	row := t.Rows[index]
	return a.index == index && t.ownsPayment(&a.rent) && row.State == "energy" &&
		row.RentalHash == a.rent.Hash && row.Hash == "" && t.PendingHash == "" && !t.FeeReview
}

func (s *Session) planBatchRenewal(ctx context.Context, r *batchRun, i int, t BatchTask, rows []int) (*batchPlan, error) {
	a := r.renewal
	if len(rows) == 0 || !a.matches(t, rows[0]) {
		return nil, errBatchLeaseChanged
	}
	prior := a.rent
	state, err := r.node.receipt(ctx, &prior)
	if err != nil {
		return nil, err
	}
	if state != "confirmed" {
		return nil, errors.New("原租金回执或网络费无法核实，请检查原交易")
	}
	if prior.BatchFee != a.rent.BatchFee {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
			return nil, errBatchLeaseChanged
		}
		return nil, s.disputeBatchFee(i, t, a.rent)
	}
	return a.replacement(ctx, r.node, t)
}

func (a *batchRenewal) replacement(ctx context.Context, c node, t BatchTask) (*batchPlan, error) {
	probe, err := c.tronResources(ctx, t.From)
	if err != nil {
		return nil, err
	}
	if !probe.hasQuotaData() {
		return nil, errBatchResourceData
	}
	token, inputs, err := c.batchTokenDraft(ctx, t, a.index)
	if err != nil {
		return nil, err
	}
	if probe.Energy >= token.Tron.Energy || inputs.resources.Energy >= token.Tron.Energy {
		return c.payWithBatchLease(ctx, t, a.index, token, inputs, probe)
	}
	if a.resample {
		// An inconsistent reading requires another independent low sample
		// before spending. The grant remains bound to this exact rent.
		return nil, batchEnergyShortfall{available: inputs.resources.Energy, required: token.Tron.Energy, simulated: true}
	}
	plan, err := c.planBatchRent(ctx, t, a.index, token, inputs)
	if err != nil {
		return nil, err
	}
	limit, err := parseAmount(t.RentalAmount, 6)
	price, priceErr := parseAmount(plan.d.Amount, 6)
	if err != nil || priceErr != nil || price.Cmp(limit) > 0 {
		return nil, errors.New("补租金额超出本次授权，请核对租用设置")
	}
	current, err := c.batchEnergyStake(ctx, t.From)
	if err != nil {
		return nil, err
	}
	last, err := c.tronResources(ctx, t.From)
	if err != nil {
		return nil, err
	}
	if !last.hasQuotaData() {
		return nil, errBatchResourceData
	}
	if last.Energy >= token.Tron.Energy || current != plan.delegated {
		return nil, errBatchStakeChanged
	}
	return plan, nil
}
