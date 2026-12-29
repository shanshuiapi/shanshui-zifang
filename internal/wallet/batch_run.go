package wallet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Every grant owns one immutable list of row positions. It is invalidated by
// identity, PIN, route and lock changes. Only the worker's I/O runs unlocked.
type batchRun struct {
	epoch           uint64
	approvedHere    map[int]bool
	id              string
	account         uint32
	primary         Network
	stopRead        context.CancelCauseFunc
	apiChanged      chan struct{}
	node            node
	link            Link
	key             *ecdsa.PrivateKey
	allowed         []int
	revoke          bool
	retry           bool
	recheck         []Entry
	renewal         *batchRenewal
	autoRenew       bool
	autoRentHash    string
	leaseHash       string
	leaseUntil      time.Time
	energyEstimate  int64
	nextEnergyQuote time.Time
	nextLeaseCheck  time.Time
	leaseNotice     string
	withdrawn       bool
	lastShort       time.Time
	pollDelay       time.Duration
	draftRetries    int
	previous        <-chan struct{}
	done            chan struct{}
	cancel          context.CancelFunc
	expires         time.Time
	order           int64
}

func (s *Session) batchTail(index uint32, network string) *batchRun {
	var tail *batchRun
	for _, r := range s.runs {
		if r.account == index && r.node.ID == network && (tail == nil || r.order > tail.order) {
			tail = r
		}
	}
	return tail
}
func (s *Session) hasBatch(index uint32, network string) bool {
	return s.batchTail(index, network) != nil
}
func (s *Session) endBatch(id string) {
	if r := s.runs[id]; r != nil {
		delete(s.runs, id)
		r.cancel()
		wipeKey(r.key)
	}
}
func (s *Session) authorizeBatch(i int, t BatchTask, c node, q Command) error {
	if q.epoch != paymentEpoch.Load() {
		return errPaymentInvalidated
	}
	revoke := q.Action == "batch-revoke"
	if revoke && (t.Mode != "contract" || t.PendingHash != "" || s.hasBatch(t.AccountIndex, t.Network)) {
		return errors.New("请先核验待确认交易并暂停同账户的分发任务")
	}
	if !revoke && (t.State == "stopped" || t.State == "completed") {
		return errors.New("任务已结束")
	}
	// The network fee reservation may be exhausted after approval. A new PIN
	// confirmation can change only this budget, never the recipient list.
	if q.Amount != "" {
		decimals := c.native().Decimals
		next, err := parseAmount(q.Amount, decimals)
		if err != nil {
			return errors.New("请填写有效的网络费用上限")
		}
		committed := t.FeeUsed
		if t.FeeReview {
			// The old aggregate can equal the limit. Reconcile it before
			// enforcing the new ceiling against the next signature.
			committed = t.FeePaid
		}
		if committed != "0" {
			used, err := parseAmount(committed, decimals)
			if err != nil || used.Cmp(next) >= 0 {
				return errors.New("新的网络费上限须高于已占用的预算")
			}
		}
		t.FeeLimit = display(next, decimals)
	}
	retry := q.Action == "batch-retry"
	if q.AutoRenew && (t.Mode != "rent" || !c.Tron || revoke) {
		return errors.New("仅 TRON 逐笔租能量任务支持自动补租")
	}
	if t.PendingHash != "" {
		return errors.New("请先核实原交易，避免重复付款")
	}
	var renewal *batchRenewal
	if q.Action == "batch-renew" {
		var err error
		renewal, err = t.renewalFor(q, s.vault.data.Payments)
		if err != nil {
			return err
		}
	}
	if t.Mode == "rent" {
		// Queue behind another live grant in this account. A paused lease
		// must be resumed first so the queue cannot block its recovery.
		owner := s.tronBatchAt(c.Network, t.From)
		if owner != nil && owner.ID != t.ID && (s.runs[owner.ID] == nil || owner.AccountIndex != t.AccountIndex) {
			return errTronBatchBusy
		}
		if retry && t.hasPaidLease() {
			return errors.New("请先继续任务，处理已付租金的明细")
		}
		if !t.matchesRentalPreset(s.rentalPreset()) {
			return errors.New("租赁服务商或金额已变更，请核对原始设置")
		}
	}
	var allowed []int
	for j, row := range t.Rows {
		if revoke {
			break
		}
		if retry && row.State == "failed" || !retry && (row.State == "waiting" || row.State == "energy") {
			allowed = append(allowed, j)
		}
	}
	if !revoke && len(allowed) == 0 && t.PendingHash == "" {
		return errors.New("没有符合条件的待执行明细")
	}
	for _, p := range s.vault.data.Payments {
		if p.Network == t.Network && p.AccountIndex == t.AccountIndex && p.TaskID != t.ID && (p.needsReceipt() || p.Rental != nil) && s.runs[p.TaskID] == nil {
			return errors.New("请先核实此账户的上一笔交易或租金")
		}
	}
	checks, err := t.retryChecks(allowed, s.vault.data.Payments)
	if err != nil {
		return err
	}
	seed, err := s.paymentSeed(q.PIN)
	if err != nil {
		return err
	}
	key, err := deriveKey(seed, c.Tron, t.AccountIndex)
	clear(seed)
	if err != nil {
		return err
	}
	if q.epoch != paymentEpoch.Load() {
		wipeKey(key)
		return errPaymentInvalidated
	}
	r := &batchRun{
		epoch: q.epoch, approvedHere: make(map[int]bool), id: t.ID, account: t.AccountIndex,
		node: c, primary: c.Network, apiChanged: make(chan struct{}, 1), link: s.link, key: key, allowed: allowed, revoke: revoke, retry: retry,
		recheck: checks, renewal: renewal, autoRenew: q.AutoRenew,
		done: make(chan struct{}), expires: time.Now().Add(30 * time.Minute),
	}
	t.Message, t.Expires = "", r.expires.UnixMilli()
	if tail := s.batchTail(t.AccountIndex, t.Network); tail != nil {
		r.previous = tail.done
		r.order = tail.order + 1
		t.State = "queued"
	} else if !revoke {
		t.State = "running"
	}
	if revoke {
		t.Message = "正在核对剩余授权"
	}
	if err = s.saveBatch(i, t, nil); err != nil {
		wipeKey(key)
		return err
	}
	s.clearSingleUse()
	if s.runs == nil {
		s.runs = make(map[string]*batchRun)
	}
	parent := s.routeContext
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithDeadline(parent, r.expires)
	r.cancel = cancel
	s.runs[t.ID] = r
	go s.batchLoop(ctx, r)
	return nil
}
func (s *Session) batchLoop(ctx context.Context, r *batchRun) {
	// Keep the FIFO barrier even if a queued task in the middle is cancelled.
	defer close(r.done)
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.runs[r.id] == r {
			s.endBatch(r.id)
		}
	}()
	if r.previous != nil {
		select {
		case <-r.previous:
		case <-ctx.Done():
			s.mu.Lock()
			if s.runs[r.id] == r {
				s.endBatch(r.id)
			}
			s.mu.Unlock()
			<-r.previous
			return
		}
	}
	for ctx.Err() == nil {
		delay, err := s.batchTick(ctx, r)
		if err != nil {
			s.mu.Lock()
			if s.runs[r.id] == r {
				i := s.batchIndex(r.id)
				if i >= 0 {
					t := s.batchSnapshot(i)
					if !r.revoke {
						t.State = "paused"
					}
					t.Expires, t.Message = 0, err.Error()
					if t.PendingHash != "" {
						t.Message = "原交易待核实，请检查回执。" + t.Message
					}
					_ = s.saveBatch(i, t, nil)
				}
			}
			s.mu.Unlock()
			return
		}
		if delay < 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-r.apiChanged:
		case <-time.After(delay):
		}
	}
}
func (s *Session) batchActive(ctx context.Context, r *batchRun) bool {
	return r.epoch == paymentEpoch.Load() && s.runs[r.id] == r && ctx.Err() == nil && time.Now().Before(r.expires) && s.vault.journal != nil && s.vault.data.PIN.Failures < pinLimit
}
func (s *Session) batchEntry(t BatchTask) (Entry, error) {
	for i := len(s.vault.data.Payments) - 1; i >= 0; i-- {
		p := s.vault.data.Payments[i]
		if p.Hash == t.PendingHash && t.ownsPayment(&p) {
			return p, nil
		}
	}
	return Entry{}, errors.New("找不到原交易，已暂停以避免重复支付")
}

// Before signing there is no journal timestamp. Retry only interrupted
// reads, with fresh balances and a new quote on each tick.
func (r *batchRun) retryDraft(err error) (time.Duration, error) {
	if r.node.canSwitchRPC(err) {
		return 0, nil
	}
	var interruption nodeTransportError
	if !errors.As(err, &interruption) || errors.Is(err, context.Canceled) || r.draftRetries >= 2 {
		return -1, err
	}
	r.draftRetries++
	delay := time.Duration(r.draftRetries) * 3 * time.Second
	if interruption.throttled {
		delay = 30 * time.Second
	}
	return r.node.retryDelay(err, delay), nil
}

// Limit transport retries to the original receipt or paid-lease window.
func (r *batchRun) retryRead(deadline time.Time, err error) (time.Duration, error) {
	remaining := time.Until(deadline)
	if remaining > 0 && r.node.canSwitchRPC(err) {
		return 0, nil
	}
	var interruption nodeTransportError
	if remaining <= 0 || !errors.As(err, &interruption) || errors.Is(err, context.Canceled) {
		return -1, err
	}
	r.pollDelay = min(30*time.Second, max(3*time.Second, 2*r.pollDelay))
	if interruption.throttled {
		r.pollDelay = 30 * time.Second
	}
	return min(r.node.retryDelay(err, r.pollDelay), remaining), nil
}

func (s *Session) retryBatchPlan(r *batchRun, deadline time.Time, err error) (time.Duration, error) {
	if deadline.IsZero() {
		if r.node.Tron && errors.Is(err, errBatchResourceData) {
			err = nodeTransportError{error: errors.New("节点缺少付款账户或额度数据，暂缓支付租金")}
		}
		return r.retryDraft(err)
	}
	delay, cause := r.retryRead(deadline, err)
	if cause == nil {
		s.mu.Lock()
		r.resetLeaseSamples()
		r.leaseNotice = "节点查询暂时中断，正在重试原租单。"
		s.mu.Unlock()
	}
	return delay, cause
}

// Keep the first few confirmations responsive. A slow finalization can
// otherwise consume the same RPC budget as a new payment every few seconds.
func batchReceiptDelay(age time.Duration) time.Duration {
	switch {
	case age >= 45*time.Second:
		return 10 * time.Second
	case age >= 15*time.Second:
		return 6 * time.Second
	default:
		return 3 * time.Second
	}
}

func (r *batchRun) remainingRows(t BatchTask) []int {
	rows := make([]int, 0, len(r.allowed))
	for _, j := range r.allowed {
		state := t.Rows[j].State
		if state == "waiting" || state == "energy" || r.retry && state == "failed" {
			rows = append(rows, j)
		}
	}
	return rows
}

var errBatchAPIChanged = errors.New("任务节点已更新")

// Changing the API invalidates reads on the previous endpoint, not the
// payment grant. Only the worker writes r.node, once per complete round.
func (s *Session) updateBatchAPI(n Network) {
	for _, r := range s.runs {
		if r.node.ID == n.ID {
			r.primary = n
			if r.stopRead != nil {
				r.stopRead(errBatchAPIChanged)
			} else {
				select {
				case r.apiChanged <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (s *Session) batchTick(ctx context.Context, r *batchRun) (time.Duration, error) {
	round, cancel := context.WithCancelCause(withWalletPriority(ctx, priorityPayment))
	defer cancel(nil)
	s.mu.Lock()
	if r.primary.ID == "" {
		r.primary = r.node.Network
	}
	next := r.primary.preferredRPC()
	if next.rpc != r.node.rpc || next.indexer != r.node.indexer || next.api != r.node.api {
		r.resetLeaseSamples()
		r.nextEnergyQuote = time.Time{}
		r.pollDelay = 0
		r.node.Network = next
	}
	r.stopRead = cancel
	s.mu.Unlock()
	delay, err := s.batchStep(round, r)
	s.mu.Lock()
	r.stopRead = nil
	s.mu.Unlock()
	if errors.Is(context.Cause(round), errBatchAPIChanged) && (err == nil || errors.Is(err, context.Canceled)) {
		return 0, nil
	}
	return delay, err
}

func (s *Session) batchStep(ctx context.Context, r *batchRun) (time.Duration, error) {
	s.mu.Lock()
	if !s.batchActive(ctx, r) {
		s.mu.Unlock()
		return -1, nil
	}
	i := s.batchIndex(r.id)
	if i < 0 {
		s.mu.Unlock()
		return -1, errors.New("任务已失效")
	}
	t := s.batchSnapshot(i)
	// Recheck after the FIFO barrier. A predecessor may have paused after
	// paying rent, or have a final receipt still awaiting reconciliation.
	if t.PendingHash == "" {
		if owner := s.tronBatchAt(r.node.Network, t.From); owner != nil && owner.ID != t.ID {
			s.mu.Unlock()
			return -1, errTronBatchBusy
		}
	}
	if t.State == "queued" {
		t.State = "running"
		if err := s.saveBatch(i, t, nil); err != nil {
			s.mu.Unlock()
			return -1, err
		}
		t.Revision++
	}
	if t.RouteID != s.vault.data.RouteID {
		s.mu.Unlock()
		return -1, errors.New("绑定链路已改变")
	}
	var rows []int
	var retryUntil time.Time
	if t.PendingHash == "" && len(r.recheck) == 0 && !t.FeeReview {
		rows = r.remainingRows(t)
		if t.Mode == "rent" && len(rows) > 0 {
			row := t.Rows[rows[0]]
			if row.State == "energy" && row.RentalHash != "" && row.Hash == "" {
				r.observeLease(row)
				retryUntil = r.expires
			}
		}
	}
	if r.link.Status().State != "ready" {
		r.resetLeaseSamples()
		s.mu.Unlock()
		return 4 * time.Second, nil
	}
	var prior Entry
	var missing []Entry
	var err error
	if t.PendingHash != "" {
		prior, err = s.batchEntry(t)
	} else if t.FeeReview {
		missing = t.unpricedPayments(s.vault.data.Payments)
	}
	if err == nil && t.PendingHash == "" {
		for _, p := range s.vault.data.Payments {
			if p.AccountIndex == r.account && p.Network == r.node.ID && (p.needsReceipt() || p.Rental != nil) {
				err = errors.New("同账户的上一笔交易或租金仍待核验")
				break
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return -1, err
	}
	if t.PendingHash != "" {
		retryUntil = time.UnixMilli(prior.At).Add(3 * time.Minute)
	}
	readTimeout := 45 * time.Second
	if !retryUntil.IsZero() {
		remaining := time.Until(retryUntil)
		if remaining <= 0 {
			return -1, errors.New("原交易或租单查询超时，请核对后继续")
		}
		readTimeout = min(readTimeout, remaining)
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	err = r.node.verify(readCtx)
	if t.PendingHash != "" {
		state := prior.State
		if err == nil && (prior.needsReceipt() || r.node.Tron && state == "unknown") {
			state, err = r.node.receipt(readCtx, &prior)
		}
		if err != nil {
			if time.Now().Before(retryUntil) && r.node.canSwitchRPC(err) {
				return 0, nil
			}
			if !interruptedNodeRequest(err) {
				return -1, err
			}
			// The monitor may have settled this hash while the request failed.
			state = prior.State
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.batchActive(ctx, r) {
			return -1, nil
		}
		if s.vault.data.Batches[i].Revision != t.Revision {
			return 0, nil
		}
		if resolveErr := s.resolveBatchReceipt(i, t, prior, state); resolveErr != nil {
			return -1, resolveErr
		}
		if !s.batchActive(ctx, r) {
			return -1, nil
		}
		pending := s.vault.data.Batches[i].PendingHash != ""
		if err != nil && pending {
			return r.retryRead(retryUntil, err)
		}
		r.pollDelay = 0
		if pending {
			remaining := time.Until(retryUntil)
			if remaining <= 0 {
				return -1, errors.New("等待确认超时")
			}
			return min(batchReceiptDelay(time.Since(time.UnixMilli(prior.At))), remaining), nil
		}
		if r.revoke {
			return -1, nil
		}
		return 0, nil
	}
	if err != nil {
		return s.retryBatchPlan(r, retryUntil, err)
	}
	if len(r.recheck) > 0 {
		return s.checkBatchFailure(readCtx, r, i, t)
	}
	if t.FeeReview {
		if err = r.node.readBatchFees(readCtx, missing); err != nil {
			return r.retryDraft(err)
		}
		r.draftRetries = 0
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
			return -1, nil
		}
		return 0, s.saveBatchFees(i, t, missing)
	}
	if len(rows) == 0 && !r.revoke {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.batchActive(ctx, r) {
			return -1, nil
		}
		if s.vault.data.Batches[i].Revision != t.Revision {
			return 0, nil
		}
		t.finish()
		return -1, s.saveBatch(i, t, nil)
	}
	var plan *batchPlan
	if r.renewal != nil {
		plan, err = s.planBatchRenewal(readCtx, r, i, t, rows)
	} else if !retryUntil.IsZero() {
		plan, err = r.node.batchLeasePlan(readCtx, t, rows[0], r.minimumEnergy())
	} else {
		plan, err = r.node.batchPlan(readCtx, t, rows, r.revoke)
	}
	var shortage batchEnergyShortfall
	if !retryUntil.IsZero() && (errors.As(err, &shortage) || errors.Is(err, errAwaitingBatchDelegation) ||
		errors.Is(err, errBatchStakeChanged) || errors.Is(err, errBatchResourceData) || errors.Is(err, errWithdrawnDelegation)) {
		r.pollDelay = 0
		return s.waitForLease(ctx, r, i, t, rows[0], err)
	}
	if err != nil {
		return s.retryBatchPlan(r, retryUntil, err)
	}
	r.draftRetries = 0
	r.pollDelay = 0
	if plan == nil {
		return -1, errors.New("本次交易计划未能核实，请核对原交易")
	}
	s.mu.Lock()
	if errors.Is(context.Cause(ctx), errBatchAPIChanged) {
		s.mu.Unlock()
		return 0, nil
	}
	if !s.batchActive(ctx, r) || s.vault.data.Batches[i].Revision != t.Revision {
		s.mu.Unlock()
		return -1, errors.New("任务状态或链路已变化")
	}
	if readCtx.Err() != nil || r.link.Status().State != "ready" {
		r.resetLeaseSamples()
		s.mu.Unlock()
		if r.node.Tron {
			return 4 * time.Second, nil
		}
		return -1, errors.New("任务状态或链路已变化")
	}
	if plan.kind == distributionApprove && r.approvedHere[plan.rows[0]] {
		s.mu.Unlock()
		return -1, errors.New("本组额度尚未更新，已暂停。请核对原授权后重新确认")
	}
	p, err := s.signBatch(readCtx, i, t, r, plan)
	if err == nil {
		r.signedBatchStep(plan.kind, p.Hash)
	}
	if err == nil && plan.kind == distributionApprove {
		r.approvedHere[plan.rows[0]] = true
	}
	s.mu.Unlock()
	if err != nil {
		return -1, err
	}
	// A lock during the journal write leaves the signed transaction available
	// for manual verification and replay, without starting a new broadcast.
	if r.epoch != paymentEpoch.Load() || readCtx.Err() != nil {
		return -1, errors.New("已保存签名，授权已失效，请核对原交易后重播")
	}
	// A lost reply enters the ordinary receipt loop. The journaled hash
	// blocks all planning and signing until its original receipt is settled.
	if err = r.node.broadcastPayment(readCtx, p, r.epoch); err != nil {
		if errors.Is(err, errBroadcastDeferred) || errors.Is(err, errPaymentInvalidated) {
			return -1, err
		}
		if !r.node.canSwitchRPC(err) && !interruptedNodeRequest(err) {
			return -1, errors.New("已保存签名，广播结果未知")
		}
	}
	return 2 * time.Second, nil
}
func (t *BatchTask) finish() {
	t.Expires = 0
	if t.State == "stopped" {
		return
	}
	t.State = "completed"
	if slices.ContainsFunc(t.Rows, func(r BatchRow) bool { return r.State != "confirmed" }) {
		t.State = "partial"
	}
}
func (s *Session) resolveBatchReceipt(i int, t BatchTask, p Entry, state string) error {
	if t.PendingHash == "" || t.PendingHash != p.Hash {
		return errors.New("任务交易已切换")
	}
	// The monitor can finalize a payment during RPC I/O. Never downgrade a
	// durable final result on an older or temporarily empty node response.
	current, lookupErr := s.batchEntry(t)
	if lookupErr != nil {
		return lookupErr
	}
	if current.State == "confirmed" || current.State == "failed" {
		if state == current.State && current.BatchFee != "" && p.BatchFee != "" && current.BatchFee != p.BatchFee {
			return s.disputeBatchFee(i, t, current)
		}
		if state != current.State || current.BatchFee != "" && (current.BatchResources != nil || p.BatchResources == nil) {
			p = current
		}
		state = current.State
	}
	if state == "unknown" || state == "pending" || state == "included" {
		return nil
	}
	if state != "confirmed" && state != "failed" {
		return fmt.Errorf("交易结果 %s 无法确认，禁止再次支付", state)
	}
	t.Message = ""
	return s.applyBatchReceipt(i, t, p, state)
}

func (s *Session) applyBatchReceipt(i int, t BatchTask, p Entry, state string) error {
	failed := state != "confirmed"
	for _, index := range t.PendingRows {
		row := &t.Rows[index]
		switch {
		case failed:
			row.State, row.Message = "failed", "链上执行失败"
		case t.PendingKind == "rental":
			row.State, row.Message = "energy", "租金已确认，等待新增委托和可用能量"
		case t.PendingKind == distributionApprove:
			row.State, row.Message = "waiting", "授权已确认，等待分发"
		default:
			row.State, row.Message = "confirmed", ""
		}
	}
	if t.PendingKind == distributionRevoke {
		t.Message, t.Expires = "已撤销剩余授权", 0
		if failed {
			t.Message = "撤销授权失败，请核对回执"
		}
		for j := range t.Rows {
			if !failed && t.Rows[j].State == "waiting" {
				t.Rows[j].ApprovalHash = ""
			}
		}
	} else if failed {
		if t.State != "stopped" {
			t.State = "paused"
		}
		t.Message, t.Expires = "有明细执行失败，请核对后处理", 0
	}
	t.PendingHash, t.PendingKind, t.PendingRows = "", "", nil
	// Until each retry is signed, its row still records the previous failure.
	// A successful earlier group must leave the grant alive for those rows.
	r := s.runs[t.ID]
	retrying := !failed && r != nil && r.retry
	if !slices.ContainsFunc(t.Rows, func(row BatchRow) bool {
		return row.State != "confirmed" && (retrying || row.State != "failed")
	}) {
		t.finish()
	}
	err := s.vault.change(func(d *accountState) {
		for j := range d.Payments {
			entry := &d.Payments[j]
			if t.ownsPayment(entry) && entry.Hash == p.Hash {
				if p.BatchFee != "" || entry.State != state {
					entry.BatchFee, entry.BatchResources = p.BatchFee, p.BatchResources
				}
				updatePayment(entry, state)
			}
		}
		t.tronFeeSummary(d.Payments)
		t.Revision++
		d.Batches[i] = t
	})
	if err == nil && (failed || t.State == "completed" || t.State == "partial") {
		s.endBatch(t.ID)
	}
	return err
}
