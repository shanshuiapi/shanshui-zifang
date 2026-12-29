package wallet

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"
)

type ScanNotice struct {
	WalletName, AccountName                                                string
	Wallet, Network, Asset, Hash, Event, Symbol, Chain, Direction, Message string
	RefreshState, Kind                                                     string `json:",omitempty"`
	Number                                                                 uint32
	Count                                                                  int
}
type scanWork struct {
	routeContext             context.Context
	c                        node
	wallet, owner, key       string
	index                    uint32
	before                   Snapshot
	pending                  []Entry
	balanceUntil             int64
	verifyCursor             bool
	quietHead, quietIncoming int64
}

type scanSource struct {
	route        context.Context
	rpc, indexer string
	api          apiEndpoints
}

func (w scanWork) source() scanSource {
	return scanSource{w.routeContext, w.c.rpc, w.c.indexer, w.c.api}
}

type scanResult struct {
	snap               Snapshot
	changes            map[string]string
	batchFees          map[string]string
	batchResources     map[string]*TronPaymentResources
	fresh              []Activity
	more               bool
	message            string
	retryAfter         time.Duration
	balancesRead       int
	delegatedEnergy    int64
	historyRead        bool
	usedStandby        bool
	incomingRead       bool
	head, incomingHead int64
}

// The batch worker owns only its current signature. Paused tasks, orphaned
// journal entries and expired grants still need ordinary receipt recovery.
// Called with s.mu held, before the read is handed to a monitor worker.
func (s *Session) batchPollsReceipt(p *Entry) bool {
	r := s.runs[p.TaskID]
	if r == nil || p.Hash == "" || r.node.ID != p.Network || r.account != p.AccountIndex || s.routeContext == nil || !s.batchActive(s.routeContext, r) {
		return false
	}
	i := s.batchIndex(p.TaskID)
	if i < 0 {
		return false
	}
	t := &s.vault.data.Batches[i]
	return t.PendingHash == p.Hash && t.ownsPayment(p)
}

func (s *Session) work(c node, index uint32, owner string) scanWork {
	d := s.vault.data
	visible := index == d.Active && c.ID == s.network.ID
	d.Active = index
	k := d.cacheKey(c.ID)
	w := scanWork{routeContext: s.routeContext, c: c, wallet: d.ID, owner: owner, key: k, index: index, before: d.Cache[k]}
	w.balanceUntil = w.balanceExpiry(visible)
	for _, p := range d.Payments {
		if p.Network != c.ID || p.AccountIndex != index {
			continue
		}
		if p.Rental != nil || p.needsReceipt() || p.At >= w.before.Balances["native"].At {
			w.balanceUntil = 0
		}
		if p.needsReceipt() && !s.batchPollsReceipt(&p) {
			w.pending = append(w.pending, p)
		}
	}
	return w
}

// Keep the live event cadence for every account. An idle, indexed account
// can skip one balance round, but a custom RPC relies on the balance itself
// to detect native deposits. Missing or newly tracked assets need a full read.
func (w scanWork) balanceExpiry(visible bool) int64 {
	if w.c.indexer == "" {
		return 0
	}
	oldest := w.before.Balances["native"].At
	for _, a := range w.c.Assets {
		oldest = min(oldest, w.before.Balances[a.key()].At)
	}
	if w.c.Tron {
		if w.before.Resources == nil || w.before.Activated == nil {
			return 0
		}
		oldest = min(oldest, w.before.Resources.At)
	}
	if oldest <= 0 || oldest > nowMS() {
		return 0
	}
	if visible {
		return oldest + time.Minute.Milliseconds()
	}
	return oldest + (2 * time.Minute).Milliseconds()
}

// The activity and deposit cursors advance independently. If one page fails,
// retry just that page on a verified standby and keep the other page intact.
type scanPageReader struct {
	node
	verifyNode func(node, context.Context) error
	verifyErr  error
}

func (r *scanPageReader) page(ctx context.Context, usesIndex bool, read func(node, context.Context) error) error {
	if r.verifyErr != nil {
		return r.verifyErr
	}
	if r.api.asBackup {
		ctx = withCursorVerification(ctx)
	}
	err := read(r.node, ctx)
	if ctx.Err() != nil || !r.canSwitchRPC(err) {
		return err
	}
	// TronGrid can be both the failed RPC and the shared address index.
	// A different RPC cannot restore a page that needs that blocked index.
	if usesIndex {
		if _, blocked := r.endpointCooldown(r.indexer); blocked != nil {
			return err
		}
	}
	r.Network = r.standbyNetwork()
	r.verifyErr = r.verifyNode(r.node, ctx)
	if r.verifyErr != nil {
		return r.verifyErr
	}
	return read(r.node, withCursorVerification(ctx))
}

func (w scanWork) read(ctx context.Context) (scanResult, error) {
	return readOnRPC(ctx, w.c, func(c node) (scanResult, error) {
		return w.readFrom(ctx, c)
	})
}

func (r *scanResult) readBalances(ctx context.Context, c node, owner string, snap *Snapshot) error {
	snap.Balances = copyBalances(snap.Balances)
	var failures []error
	if c.Tron {
		res, err := c.tronResources(ctx, owner)
		if c.canSwitchRPC(err) {
			return err
		}
		if err != nil {
			failures = append(failures, err)
		} else {
			snap.Resources = &res
		}
	}
	for _, a := range c.Assets {
		var value *big.Int
		var err error
		if !c.Tron {
			value, err = c.evmBalance(ctx, owner, a)
		} else if a.Contract == "" {
			var acct tronAccount
			acct, err = c.account(ctx, owner)
			if err == nil {
				r.delegatedEnergy = acct.receivedEnergyStake()
				active := acct.Address != ""
				snap.Activated = &active
				value = big.NewInt(acct.Balance)
			}
		} else {
			value, err = c.tokenBalance(ctx, owner, a)
		}
		if err != nil {
			if c.canSwitchRPC(err) {
				return err
			}
			failures = append(failures, err)
			continue
		}
		snap.Balances[a.key()] = Balance{display(value, a.Decimals), nowMS()}
		r.balancesRead++
	}
	return errors.Join(failures...)
}

func (w scanWork) readFrom(ctx context.Context, c node) (scanResult, error) {
	owner, snap := w.owner, w.before
	r := scanResult{changes: map[string]string{}, usedStandby: c.api.asBackup}
	if w.verifyCursor || r.usedStandby {
		ctx = withCursorVerification(ctx)
	}
	if err := c.verify(ctx); err != nil {
		return r, err
	}
	var failures []error
	reuse := ctx.Value(priorityKey{}) == priorityMonitor && !w.verifyCursor && !r.usedStandby && nowMS() < w.balanceUntil
	if !reuse {
		if err := r.readBalances(ctx, c, owner, &snap); err != nil {
			if c.canSwitchRPC(err) {
				return r, err
			}
			failures = append(failures, err)
		}
	}
	for _, p := range w.pending {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		state, err := c.receipt(ctx, &p)
		if err != nil {
			if c.canSwitchRPC(err) {
				return r, err
			}
			failures = append(failures, err)
			continue
		}
		if state != p.State && (state != "unknown" || p.State == "included") {
			r.changes[p.Hash] = state
			if p.BatchFee != "" {
				if r.batchFees == nil {
					r.batchFees = make(map[string]string)
				}
				r.batchFees[p.Hash] = p.BatchFee
				if p.BatchResources != nil {
					if r.batchResources == nil {
						r.batchResources = make(map[string]*TronPaymentResources)
					}
					r.batchResources[p.Hash] = p.BatchResources
				}
			}
		}
	}
	pages := scanPageReader{node: c, verifyNode: node.verify}
	activityCtx := ctx
	_, deposits := c.depositAsset()
	snap.KeepHistory = true
	if deposits {
		var cancel context.CancelFunc
		activityCtx, cancel = context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
	}
	err := pages.page(activityCtx, snap.TronForward == nil, func(n node, pageCtx context.Context) error {
		if err := n.tronIndexCooldown(snap.TronForward); err != nil {
			return err
		}
		var pageErr error
		r.head = 0
		r.fresh, r.more, pageErr = n.scanHistory(pageCtx, owner, &snap, &r.head)
		return pageErr
	})
	r.historyRead = err == nil
	r.fresh = liveEvents(r.fresh, w.quietHead, r.head)
	if err != nil {
		failures = append(failures, err)
	}
	if deposits {
		var fresh []Activity
		var more bool
		depositErr := pages.page(ctx, false, func(n node, pageCtx context.Context) error {
			var pageErr error
			r.incomingHead = 0
			fresh, more, pageErr = n.monitorIncoming(pageCtx, owner, &snap, &r.incomingHead)
			return pageErr
		})
		r.incomingRead = depositErr == nil
		r.fresh = append(r.fresh, liveEvents(fresh, w.quietIncoming, r.incomingHead)...)
		r.more = r.more || more && r.incomingRead
		if depositErr != nil {
			failures = append(failures, depositErr)
		}
	}
	// Refresh in the same pass as a new deposit or outgoing transfer. Keep
	// the completed history pages even if this optional balance read fails.
	if reuse && len(r.fresh) > 0 && pages.verifyErr == nil {
		if err := r.readBalances(ctx, pages.node, owner, &snap); err != nil {
			failures = append(failures, err)
		}
	}
	if e := ctx.Err(); e != nil {
		return r, e
	}
	for _, p := range w.pending {
		state, changed := r.changes[p.Hash]
		if !changed {
			continue
		}
		if state == "failed" || state == "expired" || state == "replaced" || state == "unverified" || state == "confirmed" && c.indexer == "" && p.Asset == "native" {
			a := p.Activity
			a.State = state
			r.fresh = append(r.fresh, a)
		}
	}
	r.usedStandby = pages.api.asBackup
	r.snap = snap
	if len(failures) > 0 {
		err := errors.Join(failures...)
		r.message = scanErrorText(err)
		r.retryAfter = pages.retryDelay(err, 0)
	}
	return r, nil
}

// The first finalized tip observed in this session is the boundary between
// replaying offline history and noticing a genuinely new payment. Retain this
// fixed tip while catching up so later arrivals still generate notifications.
func liveEvents(events []Activity, boundary, observed int64) []Activity {
	if boundary == 0 {
		boundary = observed
	}
	return slices.DeleteFunc(events, func(a Activity) bool { return a.Height <= boundary })
}
func (r scanResult) refreshNotice(note ScanNotice, n Network, err error) ScanNotice {
	if err != nil {
		note.RefreshState, note.Message = "failed", "余额和活动未更新。"+scanErrorText(err)
		return note
	}
	if r.message == "" {
		note.RefreshState, note.Message = "complete", "余额和活动已刷新"
		if r.more {
			note.RefreshState, note.Message = "catching-up", "余额已刷新，正在同步最新活动"
		}
		return note
	}
	note.RefreshState = "partial"
	balances := "余额已刷新"
	if r.balancesRead == 0 {
		balances = "余额未更新"
	} else if r.balancesRead < len(n.Assets) {
		balances = fmt.Sprintf("%d/%d 项余额已刷新", r.balancesRead, len(n.Assets))
	}
	activity := "活动已刷新"
	switch {
	case !r.historyRead && r.incomingRead && r.more:
		activity = "正在同步稳定币入账，其他活动未更新"
	case !r.historyRead && r.incomingRead:
		activity = "已核对稳定币入账，其他活动未更新"
	case !r.historyRead:
		activity = "活动未更新"
	case r.more:
		activity = "正在同步最新活动"
	}
	if _, deposits := n.depositAsset(); deposits && r.historyRead && !r.incomingRead {
		activity += "，稳定币入账核对未完成"
	}
	if r.balancesRead == 0 && !r.historyRead && !r.incomingRead {
		note.RefreshState = "failed"
	}
	note.Message = balances + "，" + activity + "。" + r.message
	return note
}

// Custom RPCs provide no native-transfer index. A balance increase is observable
// after the first successful balance read, but has no transaction identity.
func (w scanWork) nativeBalanceIncreased(after Snapshot) bool {
	if !strings.HasPrefix(w.c.ID, "evm-") {
		return false
	}
	before := w.before.Balances["native"].Value
	now := after.Balances["native"].Value
	if before == "" || now == before {
		return false
	}
	old, ok := new(big.Rat).SetString(before)
	current, valid := new(big.Rat).SetString(now)
	return ok && valid && current.Cmp(old) > 0
}

// Older journals may have discarded the signed bytes on an inconclusive
// receipt. The transaction hash still lets us recover the final outcome.
func (p *Entry) needsReceipt() bool {
	return len(p.Raw) > 0 || p.State == "unverified"
}

func updatePayment(p *Entry, state string) {
	p.State = state
	if state != "included" && state != "pending" && state != "unknown" && state != "unverified" {
		p.Raw = nil
	}
}
func (s *Session) saveScan(w scanWork, r scanResult) error {
	return s.vault.change(func(d *accountState) {
		cur := d.Cache[w.key]
		cur.installHistoryForward(w.before, r.snap)
		cur.installIncomingForward(w.before, r.snap)
		if r.message == "" {
			cur.MonitorCheckedAt = nowMS()
		}
		if r.balancesRead > 0 {
			cur.Balances, cur.Activated = r.snap.Balances, r.snap.Activated
		}
		if r.snap.Resources != nil && (cur.Resources == nil || cur.Resources.At <= r.snap.Resources.At) {
			cur.Resources = r.snap.Resources
		}
		mergeScanRows(&cur, w.before, r.snap)
		w.c.Network.recordArchiveFirst(&cur)
		d.Cache[w.key] = cur
		for i := range d.Payments {
			p := &d.Payments[i]
			if p.Network != w.c.ID || p.AccountIndex != w.index {
				continue
			}
			if state, ok := r.changes[p.Hash]; ok {
				if p.needsReceipt() {
					p.BatchFee, p.BatchResources = r.batchFees[p.Hash], r.batchResources[p.Hash]
					updatePayment(p, state)
				} else if state == p.State {
					d.reviewLateBatchFee(p, r.batchFees[p.Hash])
				}
			}
			p.settleRental(cur.Resources, r.delegatedEnergy)
		}
	})
}

// Live and historical reads run independently. A single shared archive slot
// leaves room for live reads within the service's routed network budget.
type scanPick struct {
	network string
	index   uint32
	manual  bool
}
type monitor struct {
	queue           []scanPick
	running         map[scanPick]context.CancelFunc
	priceTasks      sync.WaitGroup
	s               *Session
	slots           chan struct{}
	archiveSlots    chan struct{}
	archiveWake     chan scanPick
	archiveRunning  scanPick
	archiveCancel   context.CancelFunc
	archiveVerified map[string]scanSource // Owned by archiveLoop.
	changingAPI     bool                  // Protected by s.mu.
	notice          func(ScanNotice)
	stop            context.CancelFunc
	done            chan struct{}
	wake            chan struct{}
	mu              sync.Mutex
}

func newMonitor(s *Session, slots, archiveSlots chan struct{}, notice func(ScanNotice)) *monitor {
	ctx, cancel := context.WithCancel(context.Background())
	w := &monitor{s: s, slots: slots, archiveSlots: archiveSlots, notice: notice, stop: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), archiveWake: make(chan scanPick, 1)}
	w.running = make(map[scanPick]context.CancelFunc)
	go func() {
		var workers sync.WaitGroup
		workers.Go(func() { w.archiveLoop(ctx) })
		w.loop(ctx)
		workers.Wait()
		close(w.done)
	}()
	return w
}
func (w *monitor) prioritize(manual bool) {
	s := w.s
	s.mu.Lock()
	p := scanPick{s.network.ID, s.vault.data.Active, manual}
	if manual && !s.market.running {
		s.market.next = 0
	}
	s.mu.Unlock()
	w.mu.Lock()
	w.queue = slices.DeleteFunc(w.queue, func(q scanPick) bool {
		if q.network == p.network && q.index == p.index {
			p.manual = p.manual || q.manual
			return true
		}
		return !q.manual
	})
	w.queue = append(w.queue, p)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}
func (w *monitor) interrupt(includeArchive bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cancel := range w.running {
		cancel()
	}
	if includeArchive && w.archiveCancel != nil {
		w.archiveCancel()
	}
}
func (w *monitor) busy(id string, num uint32) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	match := func(p scanPick) bool { return p.network == id && p.index+1 == num }
	return w.running[scanPick{network: id, index: num - 1}] != nil || slices.ContainsFunc(w.queue, match)
}

type liveScan struct {
	work   scanWork
	manual bool
	result scanResult
	err    error
}

type sessionTip struct {
	source         scanSource
	head, incoming int64
	verified       bool
	next           time.Time
	assets         []Asset
}

// The cooldown applies only to the assets included in the last attempt.
// Keep the session's notice boundaries for tokens already being monitored.
func (tip sessionTip) waiting(n Network, now time.Time) bool {
	return now.Before(tip.next) && slices.Equal(tip.assets, n.Assets)
}

// One scheduler owns the running map. Other goroutines only read it under
// w.mu to report status or cancel work, and never edit the map.
func (w *monitor) nextLive(d accountState, ns []Network, turn *uint64, tips map[string]sessionTip) (Network, uint32) {
	count := uint64(len(ns)) * uint64(d.Count)
	now := time.Now()
	for i := uint64(0); i < count; i++ {
		pos := *turn % count
		*turn = pos + 1
		n := ns[pos%uint64(len(ns))]
		d.Active = uint32(pos / uint64(len(ns)))
		if w.running[scanPick{network: n.ID, index: d.Active}] != nil {
			continue
		}
		tip := tips[d.cacheKey(n.ID)]
		if tip.source == (scanSource{w.s.routeContext, n.rpc, n.indexer, n.api}) && tip.waiting(n, now) {
			continue
		}
		return n, d.Active
	}
	return Network{}, 0
}

// Selection and registration can straddle an API change. Recheck after
// waiting for slots, before disclosing the account to the selected provider.
func (w *monitor) canStartScan(work scanWork, archive bool) bool {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.changingAPI || !s.scanSourceMatches(work) {
		return false
	}
	return !archive || !s.batchUsesNetwork(work.c.ID) && s.vault.data.Cache[work.key].HistoryGeneration == work.before.HistoryGeneration
}

type scanCancelKey struct{}

// A scan may yield its slot to other wallets without ending its parent loop.
func withScanTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	return context.WithValue(ctx, scanCancelKey{}, cancel), cancel
}

// Reads for different scopes can overlap within the shared two-slot budget.
// Only the owning loop applies a result, advances a cursor or emits a notice.
func (w *monitor) readLive(ctx context.Context, scan liveScan, completed chan<- liveScan) {
	defer func() { completed <- scan }()
	if !scan.manual {
		ctx = withWalletPriority(ctx, priorityMonitor)
	}
	select {
	case w.slots <- struct{}{}:
		defer func() { <-w.slots }()
	case <-ctx.Done():
		scan.err = ctx.Err()
		return
	}
	readCtx, cancel := withScanTimeout(ctx)
	defer cancel()
	stop := context.AfterFunc(scan.work.routeContext, cancel)
	defer stop()
	if !w.canStartScan(scan.work, false) {
		scan.err = context.Canceled
		return
	}
	scan.result, scan.err = scan.work.read(readCtx)
	if ctx.Err() != nil {
		scan.err = ctx.Err()
	}
}

func (w *monitor) loop(ctx context.Context) {
	defer w.priceTasks.Wait()
	var reads sync.WaitGroup
	defer reads.Wait()
	completed := make(chan liveScan, cap(w.slots))
	var turn uint64
	tips := map[string]sessionTip{}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case scan := <-completed:
			key := scanPick{network: scan.work.c.ID, index: scan.work.index}
			w.mu.Lock()
			w.running[key]()
			delete(w.running, key)
			queued := len(w.queue) > 0
			w.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(scan.err, context.Canceled) {
				w.finishLive(scan, tips)
			}
			if !queued {
				continue
			}
		case <-w.wake:
		case <-timer.C:
		}
		timer.Reset(time.Second)
		s := w.s
		s.mu.Lock()
		w.mu.Lock()
		// A payment may start while an archive page is in flight or waiting
		// for a slot. Yield that page even when both live slots are busy.
		if w.archiveCancel != nil && s.batchUsesNetwork(w.archiveRunning.network) {
			w.archiveCancel()
		}
		if len(w.running) == cap(completed) {
			w.mu.Unlock()
			s.mu.Unlock()
			continue
		}
		var pick scanPick
		for i, queued := range w.queue {
			if w.running[scanPick{network: queued.network, index: queued.index}] == nil {
				pick = queued
				w.queue = slices.Delete(w.queue, i, i+1)
				break
			}
		}
		priority, manual := pick.network != "", pick.manual
		w.mu.Unlock()
		if s.client == nil || s.link == nil || s.link.Status().State != "ready" {
			clear(tips)
			id := s.vault.account.ID
			s.mu.Unlock()
			if manual && w.notice != nil {
				w.notice(ScanNotice{Wallet: id, Network: pick.network, Number: pick.index + 1, RefreshState: "failed", Message: "链路已断开，余额和活动未更新"})
			}
			timer.Reset(2 * time.Second)
			continue
		}
		d := s.vault.data
		ns := s.availableNetworks()
		w.pollMarket(ctx, ns)
		ns = slices.DeleteFunc(ns, func(n Network) bool {
			return n.Test && !d.TestNetworks[n.ID] && d.LastNetwork != n.ID && d.Cache[n.ID].HistoryAt == 0
		})
		if len(ns) == 0 || d.Count == 0 {
			s.mu.Unlock()
			continue
		}
		var n Network
		var index uint32
		if priority {
			for _, cur := range ns {
				if cur.ID == pick.network {
					n = cur
					break
				}
			}
			index = pick.index
			if n.ID == "" || index >= d.Count {
				s.mu.Unlock()
				continue
			}
		} else {
			n, index = w.nextLive(d, ns, &turn, tips)
			if n.ID == "" {
				s.mu.Unlock()
				continue
			}
		}
		addresses, err := s.vault.branches.at(index)
		if err != nil {
			s.mu.Unlock()
			continue
		}
		work := s.work(node{n, s.client}, index, addresses.forNetwork(n))
		tip := tips[work.key]
		if tip.source != work.source() {
			tip = sessionTip{source: work.source()}
		}
		work.verifyCursor, work.quietHead, work.quietIncoming = !tip.verified, tip.head, tip.incoming
		staleSelection := priority && work.balanceUntil > 0 && work.balanceUntil <= nowMS()
		if !manual && !staleSelection && tip.waiting(n, time.Now()) {
			s.mu.Unlock()
			continue
		}
		readCtx, cancel := context.WithCancel(ctx)
		w.mu.Lock()
		w.running[scanPick{network: n.ID, index: index}] = cancel
		w.mu.Unlock()
		s.mu.Unlock()
		reads.Go(func() { w.readLive(readCtx, liveScan{work: work, manual: manual}, completed) })
	}
}

func (w *monitor) finishLive(scan liveScan, tips map[string]sessionTip) {
	s, work, r, err := w.s, scan.work, scan.result, scan.err
	n := work.c.Network
	tip := tips[work.key]
	if tip.source != work.source() {
		tip = sessionTip{source: work.source()}
	}
	s.mu.Lock()
	cur := s.vault.data.Cache[work.key]
	valid := s.scanSourceMatches(work) && cur.Through == work.before.Through && cur.IncomingThrough == work.before.IncomingThrough
	if valid && (!cur.acceptsHistoryForward(work.before, r.snap) || !cur.acceptsIncomingForward(work.before, r.snap)) {
		s.mu.Unlock()
		return
	}
	if valid && err == nil {
		// A historical page can commit during the live read. Suppress any
		// already imported finalized event, preserving receipt-status notices.
		if cur.HistoryAt != work.before.HistoryAt && len(r.fresh) > 0 {
			_, additions := mergeHistory(cur.History, r.fresh)
			newIDs := make(map[string]bool, len(additions))
			for _, a := range additions {
				newIDs[activityID(a)] = true
			}
			r.fresh = slices.DeleteFunc(r.fresh, func(a Activity) bool { return a.State == "confirmed" && !newIDs[activityID(a)] })
		}
		err = s.saveScan(work, r)
		if err == nil {
			if tip.head == 0 && r.head > 0 {
				tip.head = r.head
			}
			if tip.incoming == 0 && r.incomingHead > 0 {
				tip.incoming = r.incomingHead
			}
			_, hasDeposits := n.depositAsset()
			tip.verified = !r.usedStandby && (tip.verified || r.historyRead && (!hasDeposits || r.incomingRead))
		}
	}
	if valid {
		message := r.message
		if err != nil {
			message = scanErrorText(err)
		}
		delay := time.Minute
		if r.more {
			delay = time.Second
		}
		// Finishing a catch-up page does not renew the old balance's age.
		if message == "" && r.balancesRead == 0 && work.balanceUntil > 0 {
			delay = min(delay, max(time.Second, time.Until(time.UnixMilli(work.balanceUntil))))
		}
		if err != nil {
			delay = n.retryDelay(err, delay)
		}
		// An index can be blocked while a second live source or a receipt
		// is still making progress. Back off only the failed component.
		s.recordScanIssue(work.key, false, message, max(delay, r.retryAfter))
		tip.next = time.Now().Add(delay)
		tip.assets = n.Assets
		tips[work.key] = tip
	}
	if !valid || w.notice == nil {
		s.mu.Unlock()
		return
	}
	// The selected account can change while the scan is reading the network.
	note := ScanNotice{
		Wallet: work.wallet, WalletName: s.vault.account.Name,
		Number: work.index + 1, AccountName: s.vault.data.AccountNames[work.index+1],
		Network: n.ID, Chain: n.Name,
	}
	s.mu.Unlock()
	if note.AccountName == "" {
		note.AccountName = fmt.Sprintf("账户 %d", note.Number)
	}
	if scan.manual {
		w.notice(r.refreshNotice(note, n, err))
	}
	if err != nil {
		return
	}
	if work.quietHead > 0 && work.nativeBalanceIncreased(r.snap) {
		increase := note
		increase.Asset, increase.Symbol, increase.Direction, increase.Kind = "native", n.Native, "余额增加", "balance"
		w.notice(increase)
	}
	groups := map[string][]Activity{}
	for _, entry := range r.fresh {
		groups[entry.Asset] = append(groups[entry.Asset], entry)
	}
	for id, entries := range groups {
		entry := entries[0]
		asset, _ := n.asset(id)
		note.Count = len(entries)
		note.Asset = id
		note.Hash = entry.Hash
		note.Event, note.Kind = entry.Event, entry.Kind
		note.Symbol = asset.Symbol
		note.Direction = "到账"
		switch entry.State {
		case "failed":
			note.Direction = "交易执行失败"
		case "expired":
			note.Direction = "交易已过期"
		case "replaced":
			note.Direction = "交易已被替代"
		case "unverified":
			note.Direction = "划转待核实"
		default:
			if entry.Kind == "approval" {
				note.Direction = "授权变更"
			} else if entry.From == work.owner || !n.Tron && strings.EqualFold(entry.From, work.owner) {
				note.Direction = "转出"
			}
		}
		w.notice(note)
	}
}
func (s *Session) sync(ctx context.Context, c node) (any, error) {
	w := s.work(c, s.vault.data.Active, s.vault.addresses.forNetwork(c.Network))
	r, err := w.read(ctx)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err = s.saveScan(w, r); err != nil {
		return nil, err
	}
	view, err := s.view()
	if err != nil {
		return nil, err
	}
	return struct {
		View   View
		Notice string
	}{view, r.message}, nil
}
