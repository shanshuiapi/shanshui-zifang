package wallet

import (
	"cmp"
	"errors"
	"slices"
)

var errTronBatchBusy = errors.New("当前付款地址有批量转账正在执行或待处理，请先查看转账任务")

func (q Command) requiresFreeTronAddress() bool {
	switch q.Action {
	case "check-payment-pin", "quote", "send", "quote-rental", "set-rental", "clear-rental", "quick-enable":
		return true
	}
	return false
}

func (t *BatchTask) hasPaidLease() bool {
	return slices.ContainsFunc(t.Rows, func(row BatchRow) bool { return row.State == "energy" })
}

// Called under s.mu. A grant can disappear on pause or restart, but a signed
// transaction and an unused lease still belong to the original task. Prefer
// that task over the next grant in the queue, even during a handoff.
func (s *Session) tronBatchAt(n Network, from string) *BatchTask {
	if !n.Tron || from == "" {
		return nil
	}
	var pending, lease, first *BatchTask
	for i := range s.vault.data.Batches {
		t := &s.vault.data.Batches[i]
		if t.Network != n.ID || t.From != from {
			continue
		}
		if t.PendingHash != "" {
			// Stopping cancels future signatures. Keep tracking an existing
			// signature until its receipt or chain-confirmed expiry is known.
			if t.State == "stopped" {
				p, err := s.batchEntry(*t)
				if err == nil && (p.State == "confirmed" || p.State == "failed" || p.State == "expired") {
					continue
				}
			}
			pending = cmp.Or(pending, t)
			continue
		}
		if t.State == "stopped" || t.State == "completed" || t.State == "draft" {
			continue
		}
		if lease == nil && t.hasPaidLease() {
			lease = t
		}
		if r := s.runs[t.ID]; r != nil && (first == nil || r.order < s.runs[first.ID].order) {
			first = t
		}
	}
	// Older journals can contain a paid lease before a newer signature.
	return cmp.Or(pending, lease, first)
}

// Service.Execute serializes new authorizations. Inspect one peer at a time
// before entering the selected session so workers never need the service lock.
func (p *Service) anotherWalletUsesTronAddress(s *Session) bool {
	if !s.network.Tron {
		return false
	}
	for _, w := range p.opened {
		if w.s == s {
			continue
		}
		w.s.mu.Lock()
		busy := w.s.tronBatchAt(s.network, s.vault.addresses.TRON) != nil
		w.s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}
