package wallet

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// Called under s.mu before committing a result read outside that lock.
func (s *Session) scanSourceMatches(w scanWork) bool {
	if s.vault.data.ID != w.wallet || w.index >= s.vault.data.Count || s.client != w.c.http || s.routeContext != w.routeContext || w.routeContext.Err() != nil {
		return false
	}
	for _, n := range s.availableNetworks() {
		if n.ID == w.c.ID {
			return n.rpc == w.c.rpc && n.api == w.c.api && n.indexer == w.c.indexer && slices.Equal(n.Assets, w.c.Assets)
		}
	}
	return false
}

func mergeScanRows(current *Snapshot, before, read Snapshot) {
	current.KeepHistory = current.KeepHistory || read.KeepHistory
	if read.HistoryAt == before.HistoryAt {
		return
	}
	rowsBefore := current.History
	if current.HistoryAt == before.HistoryAt {
		current.History = read.History
	} else {
		// A second reader may have corrected a previously cached event while
		// this request was waiting. Merge only rows actually added or changed
		// by this read. mergeHistory also upgrades matching unindexed rows.
		original := make(map[Activity]struct{}, len(before.History))
		for _, a := range before.History {
			original[a] = struct{}{}
		}
		var changed []Activity
		for _, a := range read.History {
			if _, unchanged := original[a]; !unchanged {
				changed = append(changed, a)
			}
		}
		if len(changed) > 0 {
			current.History, _ = mergeHistory(current.History, changed)
		}
	}
	current.HistoryAt = max(current.HistoryAt+1, read.HistoryAt)
	current.markLedgerChange(rowsBefore)
}

// A manual reset targets the exact key that was reset in the vault. It never
// interrupts the forward monitor, even if the user changes the active wallet.
func (w *monitor) restartHistory(pick scanPick) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.archiveCancel != nil && w.archiveRunning == pick {
		w.archiveCancel()
	}
	select {
	case <-w.archiveWake:
	default:
	}
	w.archiveWake <- pick
}

// A wallet's child accounts share the selected network's API quota. Only
// live grants in this session defer its reverse scans. Called under s.mu.
func (s *Session) batchUsesNetwork(network string) bool {
	for _, r := range s.runs {
		if r.node.ID == network && s.routeContext != nil && s.batchActive(s.routeContext, r) {
			return true
		}
	}
	return false
}

// Round-robin across the wallet's account/network pairs, including those
// whose pages are closed. Completed scopes cost no network calls or writes.
func (w *monitor) nextArchive(turn *uint64, priority scanPick) (scanWork, bool) {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.vault.data
	if s.client == nil || s.link == nil || s.link.Status().State != "ready" {
		return scanWork{}, false
	}
	ns := s.availableNetworks()
	count := uint64(len(ns)) * uint64(d.Count)
	for i := uint64(0); i < count; i++ {
		pos := (*turn + i) % count
		n := ns[pos%uint64(len(ns))]
		index := uint32(pos / uint64(len(ns)))
		if priority.network != "" && (priority.network != n.ID || priority.index != index) {
			continue
		}
		d.Active = index
		key := d.cacheKey(n.ID)
		snap := d.Cache[key]
		if n.Test && !d.TestNetworks[n.ID] && d.LastNetwork != n.ID && snap.HistoryAt == 0 {
			continue
		}
		if !n.historyPending(snap) && !n.incomingPending(snap) {
			continue
		}
		if s.batchUsesNetwork(n.ID) {
			continue
		}
		backoff := s.scanIssues[key].archive
		if priority.network == "" && backoff != nil && nowMS() < backoff.RetryAt {
			continue
		}
		addresses, err := s.vault.branches.at(index)
		if err != nil {
			continue
		}
		*turn = pos + 1
		return scanWork{routeContext: s.routeContext, c: node{n, s.client}, wallet: d.ID, owner: addresses.forNetwork(n), key: key, index: index, before: snap}, true
	}
	return scanWork{}, false
}

func (w *monitor) archiveLoop(ctx context.Context) {
	var turn uint64
	for {
		var priority scanPick
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case priority = <-w.archiveWake:
			timer.Stop()
		case <-timer.C:
		}
		work, ok := w.nextArchive(&turn, priority)
		if !ok {
			continue
		}
		pick := scanPick{network: work.c.ID, index: work.index}
		readCtx, cancel := context.WithCancel(ctx)
		stopRoute := context.AfterFunc(work.routeContext, cancel)
		w.mu.Lock()
		w.archiveRunning, w.archiveCancel = pick, cancel
		w.mu.Unlock()
		err := w.archiveOne(readCtx, work)
		w.mu.Lock()
		w.archiveRunning, w.archiveCancel = scanPick{}, nil
		w.mu.Unlock()
		stopRoute()
		cancel()
		if !errors.Is(err, context.Canceled) {
			w.s.finishArchive(work, err)
		}
	}
}

func (s *Session) finishArchive(work scanWork, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.scanSourceMatches(work) || s.vault.data.Cache[work.key].HistoryGeneration != work.before.HistoryGeneration {
		return
	}
	if err == nil {
		s.recordScanIssue(work.key, true, "", 0)
		return
	}
	delay := 15 * time.Second
	if last := s.scanIssues[work.key].archive; last != nil {
		delay = min(last.delay*2, 5*time.Minute)
	}
	s.recordScanIssue(work.key, true, scanErrorText(err), work.c.retryDelay(err, delay))
}

// Cache the endpoint that actually verified the saved block hashes. The
// configured source on work stays intact for invalidating stale results.
func (w *monitor) verifyArchive(ctx context.Context, work scanWork, c node) error {
	if err := c.verify(ctx); err != nil {
		return err
	}
	source := scanSource{work.routeContext, c.rpc, c.indexer, c.api}
	if !work.verifyCursor && w.archiveVerified[work.key] == source {
		return nil
	}
	checkCtx := withCursorVerification(ctx)
	before := work.before
	if err := c.verifyMonitorCursor(checkCtx, before.MonitorBlock); err != nil {
		return err
	}
	if p := before.IncomingBlock; p != nil && (before.MonitorBlock == nil || *p != *before.MonitorBlock) {
		if err := c.verifyMonitorCursor(checkCtx, p); err != nil {
			return err
		}
	}
	if w.archiveVerified == nil {
		w.archiveVerified = make(map[string]scanSource)
	}
	w.archiveVerified[work.key] = source
	return nil
}

func depositsAdvanced(before, read Snapshot) bool {
	return read.IncomingStart != before.IncomingStart || read.IncomingArchiveThrough != before.IncomingArchiveThrough ||
		read.IncomingIndexCursor != before.IncomingIndexCursor || read.IncomingIndexRead != before.IncomingIndexRead || read.BSCReviewFrom != before.BSCReviewFrom
}

func (w *monitor) archiveOne(ctx context.Context, work scanWork) error {
	select {
	case w.archiveSlots <- struct{}{}:
		defer func() { <-w.archiveSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case w.slots <- struct{}{}:
		defer func() { <-w.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !w.canStartScan(work, true) {
		return context.Canceled
	}
	if err := work.c.tronIndexCooldown(work.before.TronReverse); err != nil {
		return err
	}
	ctx, end := withScanTimeout(withWalletPriority(ctx, priorityArchive))
	defer end()
	before := work.before
	verify := func(c node, ctx context.Context) error { return w.verifyArchive(ctx, work, c) }
	c, err := readOnRPC(ctx, work.c, func(c node) (node, error) {
		return c, verify(c, ctx)
	})
	if err != nil {
		return err
	}
	pages := scanPageReader{node: c, verifyNode: verify}
	read := before
	var generalErr, depositErr error
	if c.historyPending(before) {
		pageCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
		generalErr = pages.page(pageCtx, before.TronReverse == nil, func(n node, pageCtx context.Context) error {
			_, err := n.backfillHistory(pageCtx, work.owner, &read)
			return err
		})
		cancel()
	}
	if c.incomingPending(before) && ctx.Err() == nil {
		// The deposit engine checkpoints a successful narrow range even when
		// an optional archive/index lookup is slow. Leave time to persist it.
		deadline, _ := ctx.Deadline()
		depositCtx, cancel := context.WithDeadline(ctx, deadline.Add(-time.Second))
		depositErr = pages.page(depositCtx, false, func(n node, pageCtx context.Context) error {
			err := n.backfillIncoming(pageCtx, work.owner, &read)
			// A single pass may have completed only the range or the address
			// index. Commit that progress before reading another page.
			if depositsAdvanced(before, read) {
				return nil
			}
			return err
		})
		cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = errors.Join(generalErr, depositErr)
	if before.archiveProgressEqual(read) && incomingArchiveEqual(before, read) && before.HistoryAt == read.HistoryAt {
		return err
	}
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.vault.data.Cache[work.key]
	if ctx.Err() != nil || !s.scanSourceMatches(work) || !before.archiveProgressEqual(current) || !incomingArchiveEqual(before, current) {
		return context.Canceled
	}
	// A retry timestamp or a reduced request size alone is not progress.
	generalAdvanced := read.TronReverse != before.TronReverse || read.HistoryNativePage != before.HistoryNativePage || !maps.Equal(read.HistoryStarts, before.HistoryStarts) || !maps.Equal(read.HistoryPrefixes, before.HistoryPrefixes)
	advanced := generalAdvanced || depositsAdvanced(before, read)
	if saveErr := s.vault.change(func(d *accountState) {
		current.copyArchiveProgress(read)
		current.installIncomingReverse(read)
		mergeScanRows(&current, before, read)
		if advanced {
			current.ArchiveCheckedAt = nowMS()
		}
		c.Network.recordArchiveFirst(&current)
		d.Cache[work.key] = current
	}); saveErr != nil {
		return saveErr
	}
	// One source can be down while the other keeps finding receipts. Apply
	// scope-wide backoff only if neither reader moved its durable coverage or
	// address cursor. A retry timestamp or a changed page size alone is not
	// coverage. nextArchive still gives other accounts and networks their turn.
	if advanced {
		return nil
	}
	return err
}
