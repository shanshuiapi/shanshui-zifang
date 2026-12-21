package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
)

// TransactionInfo.fee is the total burnt in SUN, including bandwidth and
// energy. The TRX sent to the rental provider is a separate transfer.
type tronResourceReceipt struct {
	Result       string
	NetFee       int64 `json:"net_fee"`
	EnergyFee    int64 `json:"energy_fee"`
	NetUsage     int64 `json:"net_usage"`
	EnergyUsage  int64 `json:"energy_usage"`
	EnergyTotal  int64 `json:"energy_usage_total"`
	OriginEnergy int64 `json:"origin_energy_usage"`
}

func (r tronResourceReceipt) networkFee(raw json.RawMessage, native bool) string {
	var fee int64
	if len(raw) == 0 {
		// Protobuf may omit zero values. A bare status without resource
		// accounting is insufficient evidence to release a reservation.
		if r.NetUsage <= 0 || !native && (r.EnergyTotal <= 0 || r.EnergyUsage != r.EnergyTotal-r.OriginEnergy) {
			return ""
		}
	} else if bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &fee) != nil {
		return ""
	}
	if r.NetFee < 0 || r.EnergyFee < 0 || fee < r.NetFee || fee-r.NetFee < r.EnergyFee || r.NetUsage < 0 || r.EnergyUsage < 0 || r.EnergyTotal < 0 || r.OriginEnergy < 0 {
		return ""
	}
	return display(big.NewInt(fee), 6)
}

func (t BatchTask) ownsPayment(p *Entry) bool {
	return p.TaskID == t.ID && p.Network == t.Network && p.AccountIndex == t.AccountIndex && p.From == t.From
}

// Sum the immutable payment journal, including earlier failed attempts. Rows
// only reference their latest attempt. Replaying the same receipt is idempotent.
func (t *BatchTask) tronFeeSummary(payments []Entry) {
	if t.Mode != "rent" {
		return
	}
	paid, rent := new(big.Int), new(big.Int)
	seen := make(map[string]*Entry)
	t.FeeReview = false
	var transfers, attempts, rentals, waitingEnergy int
	for j := range payments {
		p := &payments[j]
		if !t.ownsPayment(p) || seen[p.Hash] != nil {
			continue
		}
		seen[p.Hash] = p
		if p.Asset != "native" {
			transfers++
		}
		if p.Hash == t.PendingHash {
			continue
		}
		if p.State != "confirmed" && p.State != "failed" {
			t.FeeReview = true
			continue
		}
		if p.Asset == "native" && p.State == "confirmed" {
			rentals++
			amount, err := parseAmount(p.Amount, 6)
			if err != nil {
				t.FeeReview = true
			} else {
				rent.Add(rent, amount)
			}
		}
		if p.BatchFee != "0" {
			fee, err := parseAmount(p.BatchFee, 6)
			if err != nil {
				t.FeeReview = true
			} else {
				paid.Add(paid, fee)
			}
		}
	}
	// Retain the old aggregate when any referenced transaction is missing.
	for _, row := range t.Rows {
		attempts += row.Attempts
		// A prior rent may have covered a failed transfer already counted
		// in attempts. Check its own journal entry without charging it twice.
		for _, hash := range row.PreviousRentalHashes {
			if p := seen[hash]; p == nil || p.Asset != "native" || hash == row.RentalHash {
				t.FeeReview = true
			}
		}
		if row.State == "energy" {
			waitingEnergy++
		}
		if row.Hash != "" && seen[row.Hash] == nil || row.RentalHash != "" && seen[row.RentalHash] == nil {
			t.FeeReview = true
		}
	}
	if rentals < transfers+waitingEnergy || transfers < attempts || len(seen) == 0 && t.FeeUsed != "0" {
		t.FeeReview = true
	}
	t.FeePaid, t.RentalPaid = display(paid, 6), display(rent, 6)
	t.FeeReserved = "0"
	if t.FeeReview || t.PendingHash != "" {
		if total, err := parseAmount(t.FeeUsed, 6); err == nil && total.Cmp(paid) > 0 {
			t.FeeReserved = display(total.Sub(total, paid), 6)
			return
		}
	}
	t.FeeUsed = t.FeePaid
}

// Bound each pass to one rental and one transfer worth of reads. A worker
// repeats this before planning a payment, committing progress between passes.
func (t BatchTask) unpricedPayments(payments []Entry) []Entry {
	var missing []Entry
	for j := range payments {
		p := &payments[j]
		if t.ownsPayment(p) && p.BatchFee == "" && p.Hash != "" && (p.State == "confirmed" || p.State == "failed") {
			missing = append(missing, *p)
			if len(missing) == 2 {
				break
			}
		}
	}
	return missing
}

func (c node) readBatchFees(ctx context.Context, missing []Entry) error {
	if len(missing) == 0 {
		return errors.New("原任务的交易记录不完整，请核对交易明细")
	}
	for j := range missing {
		p := &missing[j]
		state, err := c.receipt(ctx, p)
		if err != nil {
			return err
		}
		if state != p.State || p.BatchFee == "" {
			return errors.New("原交易的网络费尚未核实，已保留预算，请稍后核对网络费")
		}
	}
	return nil
}

// A scan can finish after the worker settled the same transaction. Invalidate
// any in-flight plan by advancing the task revision in the same journal write.
func (d *accountState) reviewLateBatchFee(p *Entry, fee string) {
	if fee == "" || p.BatchFee == "" || p.BatchFee == fee || p.TaskID == "" {
		return
	}
	for i := range d.Batches {
		task := &d.Batches[i]
		if task.Mode == "rent" && task.ownsPayment(p) {
			p.BatchFee, p.BatchResources = "", nil
			task.tronFeeSummary(d.Payments)
			task.Revision++
			return
		}
	}
}

// A conflicting response cannot release money. Keep the existing budget
// occupied and require the original hash to be checked again before signing.
func (s *Session) disputeBatchFee(i int, t BatchTask, payment Entry) error {
	payment.BatchFee, payment.BatchResources = "", nil
	if err := s.saveBatchFees(i, t, []Entry{payment}); err != nil {
		return err
	}
	return errors.New("同一交易的网络费回执不一致，请重新核对原交易")
}

func (s *Session) saveBatchFees(i int, t BatchTask, checked []Entry) error {
	return s.vault.change(func(d *accountState) {
		for j := range d.Payments {
			p := &d.Payments[j]
			if !t.ownsPayment(p) {
				continue
			}
			for _, result := range checked {
				if p.Hash == result.Hash && p.State == result.State && (p.BatchFee == "" || result.BatchFee == "") {
					p.BatchFee, p.BatchResources = result.BatchFee, result.BatchResources
				}
			}
		}
		t.tronFeeSummary(d.Payments)
		t.Revision++
		if !t.FeeReview && t.State == "paused" {
			t.Message = ""
		}
		d.Batches[i] = t
	})
}
