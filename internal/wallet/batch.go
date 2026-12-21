package wallet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// BatchInput contains only user-editable values. Execution state always comes
// from the authenticated wallet journal, never from an imported file.
type BatchItem struct{ To, Amount, Note string }
type BatchInput struct {
	Mode, Contract, FeeLimit string
	Rows                     []BatchItem
}
type BatchRow struct {
	RentalEnergy                int64                 `json:",omitempty"`
	PreviousRentalHashes        []string              `json:",omitempty"`
	RentalFee, TransferFee      string                `json:",omitempty"`
	Resources                   *TronPaymentResources `json:",omitempty"`
	RentalAddress, RentalAmount string
	BatchItem
	State, Message, Hash, RentalHash, ApprovalHash, Fee string
	Attempts                                            int
	RentalBase                                          int64
	RentalPaidAt                                        int64
}
type BatchTask struct {
	AutoRenew, RenewalPending                                        bool         `json:",omitempty"`
	LeaseCheckUntil                                                  int64        `json:",omitempty"`
	PendingExpired                                                   bool         `json:",omitempty"`
	FeePaid, FeeReserved, RentalPaid                                 string       `json:",omitempty"`
	FeeReview                                                        bool         `json:",omitempty"`
	Tiers                                                            []RentalTier `json:",omitempty"`
	ID, Name, From, Network, Mode, Contract, State, Total            string
	FeeLimit, FeeUsed, Message, RentalAddress, RentalAmount, RouteID string
	Created, Revision, Expires                                       int64
	AccountIndex                                                     uint32
	Rows                                                             []BatchRow
	PendingHash, PendingKind                                         string
	PendingRows                                                      []int
	RevokeHash                                                       string
}
type batchEstimate struct {
	Fee, Note string
	Energy    int64
	Count     int
}

func batchAsset(network string) (Asset, error) {
	switch network {
	case "bsc":
		return bscUSDT, nil
	case "tron":
		return tronUSDT, nil
	default:
		return Asset{}, errors.New("批量付款仅支持 BSC 和 TRON 主网内置 USDT")
	}
}
func (s *Session) newBatch(q Command) (BatchTask, error) {
	input := q.Batch
	var t BatchTask
	asset, err := batchAsset(s.network.ID)
	if err != nil {
		return t, err
	}
	if input == nil || len(input.Rows) == 0 || len(input.Rows) > 1000 {
		return t, errors.New("每个任务支持 1 至 1000 笔")
	}
	name := strings.TrimSpace(q.Name)
	if name == "" || utf8.RuneCountInString(name) > 80 {
		return t, errors.New("任务名称需为 1 至 80 个字符")
	}
	cap, err := parseAmount(input.FeeLimit, s.network.native().Decimals)
	if err != nil {
		return t, errors.New("请填写有效的网络费用上限")
	}
	v := s.vault
	if v.data.RouteID == "" {
		return t, errors.New("请先绑定钱包链路")
	}
	t = BatchTask{Name: name, From: v.addresses.forNetwork(s.network), Network: s.network.ID, Mode: input.Mode, RouteID: v.data.RouteID, AccountIndex: v.data.Active, Created: nowMS(), Revision: 1, State: "draft", FeeLimit: display(cap, s.network.native().Decimals), FeeUsed: "0"}
	switch {
	case t.Network == "tron" && t.Mode == "rent":
		t.FeePaid, t.FeeReserved, t.RentalPaid = "0", "0", "0"
		p := s.rentalPreset()
		if p == nil {
			return t, errors.New("请先设置能量租赁服务商和每笔租金")
		}
		t.RentalAddress, t.RentalAmount = p.Address, p.Amount
		t.Tiers = slices.Clone(p.Tiers)
		if len(t.Tiers) > 0 {
			highest := new(big.Int)
			for _, tier := range t.Tiers {
				amount, err := parseAmount(tier.Amount, 6)
				if err != nil {
					return t, err
				}
				if amount.Cmp(highest) > 0 {
					highest = amount
				}
			}
			t.RentalAmount = display(highest, 6)
		}
	case t.Network == "bsc" && t.Mode == "contract":
		t.Contract, _, err = recipient(input.Contract, false)
		if err != nil || t.Contract == asset.Contract || t.Contract == t.From {
			return t, errors.New("请填写已部署的分发合约地址")
		}
	case t.Network == "bsc" && t.Mode == "direct":
	default:
		return t, errors.New("转账方式与当前网络不匹配")
	}
	total := new(big.Int)
	for i, item := range input.Rows {
		to, _, err := recipient(item.To, s.network.Tron)
		if err != nil || to == asset.Contract || to == t.Contract || to == t.From {
			return t, fmt.Errorf("第 %d 行收款地址无效或为付款账户、代币或分发合约", i+1)
		}
		amount, err := parseAmount(item.Amount, asset.Decimals)
		if err != nil {
			return t, fmt.Errorf("第 %d 行金额无效", i+1)
		}
		if utf8.RuneCountInString(item.Note) > 160 {
			return t, fmt.Errorf("第 %d 行备注过长", i+1)
		}
		total.Add(total, amount)
		t.Rows = append(t.Rows, BatchRow{BatchItem: BatchItem{To: to, Amount: display(amount, asset.Decimals), Note: strings.TrimSpace(item.Note)}, State: "waiting"})
	}
	if total.BitLen() > 256 {
		return t, errors.New("转账总额超出代币范围")
	}
	t.Total = display(total, asset.Decimals)
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return t, err
	}
	t.ID = hex.EncodeToString(id[:])
	return t, v.change(func(d *accountState) { d.Batches = append(d.Batches, t) })
}
func (s *Session) batchIndex(id string) int {
	return slices.IndexFunc(s.vault.data.Batches, func(t BatchTask) bool { return t.ID == id })
}

// All row mutations use a private copy. A failed journal write must leave both
// the payment record and its task at the previous revision.
func (s *Session) batchSnapshot(i int) BatchTask {
	t := s.vault.data.Batches[i]
	t.Rows = slices.Clone(t.Rows)
	for j := range t.Rows {
		t.Rows[j].PreviousRentalHashes = slices.Clone(t.Rows[j].PreviousRentalHashes)
	}
	t.PendingRows = slices.Clone(t.PendingRows)
	t.Tiers = slices.Clone(t.Tiers)
	if t.Mode == "rent" && t.FeePaid == "" {
		t.tronFeeSummary(s.vault.data.Payments)
	}
	if s.runs[t.ID] == nil {
		t.Expires = 0
		if t.State == "running" || t.State == "queued" {
			t.State, t.Message = "paused", "授权已失效，请核对进度后继续"
		}
	} else if s.link == nil || s.link.Status().State != "ready" {
		t.Message = "链路中断，等待原链路恢复"
	}
	return t
}

// Polling and approval state are only for the current view. Keep them out
// of the journal, including snapshots later used by the signing worker.
func (s *Session) batchView(i int, receipts map[string]*Entry) BatchTask {
	t := s.batchSnapshot(i).withReceipts(receipts)
	r := s.runs[t.ID]
	if r == nil || t.Mode != "rent" {
		return t
	}
	t.AutoRenew, t.RenewalPending = r.autoRenew, r.renewal != nil
	if t.State != "running" || t.Message != "" || t.PendingHash != "" {
		return t
	}
	if r.leaseUntil.After(time.Now()) && r.leaseUntil.Before(r.expires) {
		t.LeaseCheckUntil = r.leaseUntil.UnixMilli()
	}
	if r.leaseNotice != "" {
		t.Message = r.leaseNotice
	} else if r.renewal != nil {
		t.Message = fmt.Sprintf("正在复核第 %d 笔原租单，能量仍不足时将按授权重租一次。", r.renewal.index+1)
	}
	return t
}

func (s *Session) saveBatch(i int, t BatchTask, entry *Entry) error {
	return s.vault.change(func(d *accountState) {
		t.Revision++
		d.Batches[i] = t
		if entry != nil {
			d.Payments = append(d.Payments, *entry)
		}
	})
}
func (s *Session) batchCommand(ctx context.Context, q Command) (any, error) {
	v := s.vault
	if q.Network != s.network.ID || q.ID != v.account.ID || q.Number != v.data.Active+1 {
		return nil, errors.New("钱包、账户或网络已切换")
	}
	if q.Action == "batch-create" {
		return s.newBatch(q)
	}
	if q.Action == "batch-list" {
		tasks := []BatchTask{}
		receipts := s.batchReceipts()
		for i := len(v.data.Batches) - 1; i >= 0; i-- {
			t := v.data.Batches[i]
			if t.AccountIndex == v.data.Active && t.Network == q.Network {
				tasks = append(tasks, s.batchView(i, receipts))
			}
		}
		return tasks, nil
	}
	i := s.batchIndex(q.TaskID)
	if i < 0 {
		return nil, errors.New("找不到转账任务")
	}
	t := s.batchSnapshot(i)
	if t.Network != q.Network || t.AccountIndex != v.data.Active || t.From != v.addresses.forNetwork(s.network) {
		return nil, errors.New("任务账户或网络不匹配")
	}
	if q.Action == "batch-pause" || q.Action == "batch-stop" {
		// A rent may have arrived while the user was opening the renewal
		// dialog. Never pause a subsequent payment or present a stale order.
		if q.Action == "batch-pause" && q.RentalHash != "" && (t.State != "running" || !t.matchesLease(q)) {
			return nil, errBatchLeaseChanged
		}
		if t.State == "completed" || t.State == "stopped" {
			return nil, errors.New("任务已经结束")
		}
		if q.Action == "batch-stop" {
			t.State = "stopped"
		} else {
			t.State = "paused"
		}
		t.Message, t.Expires = "", 0
		s.endBatch(t.ID)
		if err := s.saveBatch(i, t, nil); err != nil {
			return nil, err
		}
		return s.batchView(i, s.batchReceipts()), nil
	}
	if t.RouteID != v.data.RouteID || s.client == nil || s.link == nil || s.link.Status().State != "ready" {
		return nil, errors.New("请恢复创建任务时绑定的链路")
	}
	if s.runs[t.ID] != nil {
		return nil, errors.New("该任务正在执行，请先暂停")
	}
	c := node{s.network, s.client}
	ctx = withWalletPriority(ctx, priorityPayment)
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	switch q.Action {
	case "batch-check", "batch-resources", "batch-estimate":
		return readOnRPC(ctx, c, func(selected node) (any, error) {
			return s.readBatchCommand(ctx, selected, i, t, q)
		})
	}
	if q.Revision != t.Revision {
		return nil, errors.New("任务进度已更新，请重新核对")
	}
	if err := s.authorizeBatch(i, t, c, q); err != nil {
		return nil, err
	}
	return s.batchView(i, s.batchReceipts()), nil
}

func (s *Session) readBatchCommand(ctx context.Context, c node, i int, t BatchTask, q Command) (any, error) {
	switch q.Action {
	case "batch-check":
		if t.PendingHash != "" {
			if err := c.verify(ctx); err != nil {
				return nil, err
			}
			p, err := s.batchEntry(t)
			if err != nil {
				return nil, err
			}
			state := p.State
			if p.needsReceipt() || state == "expired" || state == "replaced" || t.Mode == "rent" && p.BatchFee == "" {
				state, err = c.receipt(ctx, &p)
				if err != nil {
					return nil, err
				}
			}
			// A confirmed TRON head past expiry releases a stopped task's address.
			// Keep the task hash for late receipts and preserve any final journal result.
			if c.Tron && t.State == "stopped" && state == "expired" && p.State != "confirmed" && p.State != "failed" {
				if p.State != state {
					err = s.mark(p, state)
				}
			} else {
				err = s.resolveBatchReceipt(i, t, p, state)
			}
			if err != nil {
				return nil, err
			}
		} else if t.FeeReview {
			if err := c.verify(ctx); err != nil {
				return nil, err
			}
			missing := t.unpricedPayments(s.vault.data.Payments)
			if err := c.readBatchFees(ctx, missing); err != nil {
				return nil, err
			}
			if err := s.saveBatchFees(i, t, missing); err != nil {
				return nil, err
			}
		}
	case "batch-resources":
		if err := s.batchResources(ctx, c, i, t, q.Offset); err != nil {
			return nil, err
		}
	case "batch-estimate":
		if err := c.verify(ctx); err != nil {
			return nil, err
		}
		return c.estimateBatch(ctx, t)
	}
	return s.batchView(i, s.batchReceipts()), nil
}
