package wallet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

var (
	errAwaitingBatchDelegation = errors.New("账户能量已足，尚未核实本笔新增委托")
	errBatchStakeChanged       = errors.New("能量或委托正在变化，重新核验原租单")
	errBatchResourceData       = errors.New("节点缺少账户资源数据，等待有效读数")
)

type batchEnergyShortfall struct {
	available, required int64
	simulated           bool
}

func (w batchEnergyShortfall) Error() string {
	if w.required == 0 {
		return fmt.Sprintf("当前可用能量 %d", w.available)
	}
	return fmt.Sprintf("当前可用能量 %d，预计需要 %d", w.available, w.required)
}

// An empty response may be valid for an inactive recipient. The payer must
// exist, or a missing pre-rent balance could make old stake look newly leased.
func (c node) batchEnergyStake(ctx context.Context, payer string) (int64, error) {
	acct, err := c.account(ctx, payer)
	if err != nil {
		return 0, err
	}
	return acct.batchStake(payer)
}

func (acct tronAccount) batchStake(payer string) (int64, error) {
	if acct.Address != payer {
		return 0, errBatchResourceData
	}
	if min(acct.Resource.Delegated, acct.Resource.DelegatedV2) < 0 || acct.Resource.DelegatedV2 > math.MaxInt64-acct.Resource.Delegated {
		return 0, errInvalidDelegation
	}
	return acct.receivedEnergyStake(), nil
}

// Reuse only the energy requirement, never an old quote or balance. A
// recipient's token state can change the cost while delivery is pending.
const batchEnergyRequote = 30 * time.Second

func (r *batchRun) minimumEnergy() int64 {
	if time.Now().Before(r.nextEnergyQuote) {
		return r.energyEstimate
	}
	return 0
}

// This is a review time, independent of the provider's rental duration and
// the lifetime of the grant. Elapsed time alone never authorizes spending.
func (r *batchRun) observeLease(row BatchRow) {
	if r.leaseHash == row.RentalHash {
		return
	}
	now := time.Now()
	r.leaseHash = row.RentalHash
	r.energyEstimate = row.RentalEnergy
	// Legacy or future timestamps cannot extend an estimate across a restart.
	age := now.Sub(time.UnixMilli(row.RentalPaidAt))
	r.nextEnergyQuote = now
	if age >= 0 && age < batchEnergyRequote {
		r.nextEnergyQuote = now.Add(batchEnergyRequote - age)
	}
	r.leaseUntil = now.Add(3 * time.Minute)
	r.nextLeaseCheck = now.Add(30 * time.Second)
	if row.RentalPaidAt == 0 || age >= 3*time.Minute {
		r.nextLeaseCheck = now
	}
	r.lastShort = time.Time{}
	r.leaseNotice = ""
	r.withdrawn = false
}

func (r *batchRun) resetLeaseSamples() {
	r.lastShort = time.Time{}
	if r.renewal != nil {
		r.renewal.resample = true
	}
}

// Only the first rent signed for a row under this grant can arm an automatic
// replacement. Neither a recovered payment nor a replacement can rearm it.
func (r *batchRun) signedBatchStep(kind, hash string) {
	r.autoRentHash = ""
	if kind == "rental" && r.autoRenew && r.renewal == nil {
		r.autoRentHash = hash
	}
	r.renewal = nil
	r.leaseHash, r.leaseNotice = "", ""
	r.leaseUntil = time.Time{}
}

// This diagnostic runs infrequently, including when the first probe after
// receipt confirmation already sees zero. A failed index is not a withdrawal.
func (r *batchRun) checkWithdrawal(ctx context.Context, t BatchTask, index int) bool {
	if time.Now().Before(r.nextLeaseCheck) {
		return false
	}
	r.nextLeaseCheck = time.Now().Add(time.Minute)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := r.node.batchRentalDelegations(checkCtx, t, t.Rows[index])
	return errors.Is(err, errWithdrawnDelegation)
}

func (s *Session) waitForLease(ctx context.Context, r *batchRun, i int, t BatchTask, index int, reason error) (time.Duration, error) {
	var shortage batchEnergyShortfall
	short := errors.As(reason, &shortage)
	withdrawn := errors.Is(reason, errWithdrawnDelegation) || short && r.renewal == nil && r.checkWithdrawal(ctx, t, index)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
		return 0, nil
	}
	now := time.Now()
	consistent := short && !r.lastShort.IsZero() && now.Sub(r.lastShort) < 30*time.Second
	r.lastShort = time.Time{}
	if short {
		r.lastShort = now
		if shortage.simulated {
			r.energyEstimate = shortage.required
			r.nextEnergyQuote = now.Add(batchEnergyRequote)
		}
	}
	if withdrawn {
		r.leaseUntil = now
		r.withdrawn = true
	}
	row := t.Rows[index]
	due := !now.Before(r.leaseUntil)
	if r.renewal != nil {
		r.renewal.resample = !short
	} else if short && r.autoRentHash == row.RentalHash && due && (consistent || withdrawn) {
		// The observation only triggers a new read of the original receipt,
		// quote, account and live resources. The next tick may still pay USDT.
		approval, err := t.checkedRenewal(index, s.vault.data.Payments)
		if err != nil {
			return -1, err
		}
		r.renewal = approval
		r.autoRentHash, r.leaseNotice = "", ""
		return 0, nil
	}
	r.leaseNotice = fmt.Sprintf("第 %d 笔 · %s。", index+1, reason)
	switch {
	case r.renewal != nil:
		r.leaseNotice += "正在复核，仍不足时按授权补租一次。"
	case r.withdrawn && short:
		r.leaseNotice += errWithdrawnDelegation.Error() + "。"
	case due && r.autoRentHash == "" && short:
		r.leaseNotice += "继续核验原租单，如需补租请选择「重新租用」。"
	}
	return min(5*time.Second, time.Until(r.expires)), nil
}
