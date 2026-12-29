package wallet

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Windows are in blocks on EVM and confirmed block time (milliseconds) on TRON.
func (c node) historyLimits() (initial, step int64) {
	switch {
	case c.Tron:
		day := (24 * time.Hour).Milliseconds()
		return day, day
	case c.historyWindow() > 0:
		return c.historyWindow(), c.historyWindow()
	case c.api.provider == tatumProvider:
		return 100, 100
	case c.ID == "base-sepolia":
		return 64, 64
	default:
		return 256, 512
	}
}

func (c node) historyRange(ctx context.Context, owner string, start, end int64) ([]Activity, error) {
	switch {
	case c.historyWindow() > 0:
		return c.sqdRange(ctx, owner, start, end)
	default:
		return c.evmRange(ctx, owner, start, end)
	}
}

func (c node) tronHistoryFloor(ctx context.Context) (int64, error) {
	var first tronBlock
	if err := c.post(ctx, "/walletsolidity/getblockbynum", map[string]int{"num": 0}, &first); err != nil {
		return 0, err
	}
	if first.Header.Raw.Number != 0 || first.Header.Raw.Timestamp <= 0 {
		return 0, errors.New("确认节点未提供有效的 TRON 创世区块时间")
	}
	return first.Header.Raw.Timestamp, nil
}

// A confirmed receipt continuation only needs the RPC. A new TRON range
// always needs the address index, even with a separate standby RPC.
func (c node) tronIndexCooldown(pending *tronReceiptPage) error {
	if !c.Tron || pending != nil {
		return nil
	}
	if until, cause := c.endpointCooldown(c.indexer); cause != nil {
		return apiRetryError{error: cause, until: until}
	}
	return nil
}

// Read one bounded archive page. Only an uninterrupted read can commit its
// rows and continuation, and it never changes the live cursor or emits notices.
func (c node) backfillHistory(ctx context.Context, owner string, snap *Snapshot) (int, error) {
	if !c.supportsHistory() {
		return 0, errors.New("当前网络没有可查询的交易索引或已跟踪代币")
	}
	if c.genericArchiveComplete(*snap) {
		return 0, nil
	}
	next := *snap
	head := next.Through
	if head == 0 {
		head = next.HistoryAnchor
	}
	if head == 0 {
		var err error
		head, _, err = c.historyTip(ctx)
		if err != nil {
			return 0, err
		}
		if head <= 0 {
			return 0, errors.New("确认区块高度无效")
		}
	}
	next.prepareHistory(c.Network, head+1, head)
	next.KeepHistory = true
	if c.Tron && next.HistoryFloor == 0 {
		floor, err := c.tronHistoryFloor(ctx)
		if err == nil && floor <= head {
			next.HistoryFloor = floor
		} else {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			// While genesis is unavailable full queries can still prove coverage
			// all the way back to the earliest positive Unix millisecond.
			next.HistoryFloor = -1
		}
	}
	floor := max(int64(1), next.HistoryFloor)
	var rows []Activity
	if next.HistoryStart > floor {
		var err error
		rows, err = c.readArchiveRange(ctx, owner, &next, floor)
		if err != nil {
			// Persist only a smaller query size after a large page failed.
			// A failed range never installs records or a coverage cursor.
			if ctx.Err() == nil {
				snap.HistorySpan = next.HistorySpan
			}
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	next.summarizeHistory()
	var additions []Activity
	if len(rows) > 0 {
		next.History, additions = mergeHistory(snap.History, rows)
	}
	next.HistoryAt = max(nowMS(), snap.HistoryAt+1)
	*snap = next
	return len(additions), nil
}

func (c node) readArchiveRange(ctx context.Context, owner string, snap *Snapshot, floor int64) ([]Activity, error) {
	end := snap.HistoryStart - 1
	_, span := c.historyLimits()
	if c.Tron {
		span *= 7
	}
	start := max(floor, end-span+1)
	// Follow the assets with the least coverage. A previously completed token
	// must not be queried again just because another contract was imported.
	var keys []string
	assets := []Asset{c.native()}
	native := false
	var prefix int64
	for _, a := range c.Assets {
		k := a.key()
		if snap.HistoryStarts[k] != end+1 {
			continue
		}
		if len(keys) == 0 {
			prefix = snap.HistoryPrefixes[k]
		}
		if c.historyWindow() > 0 && snap.HistoryPrefixes[k] != prefix {
			continue
		}
		keys = append(keys, k)
		if a.Contract == "" {
			native = true
		} else {
			assets = append(assets, a)
		}
	}
	c.Assets = assets
	if !c.Tron && c.historyWindow() == 0 && len(assets) > 1 {
		width := int64(10000)
		if c.api.provider == tatumProvider {
			width = 100
		}
		start = max(floor, end-width+1)
		if snap.HistorySpan > 0 {
			start = max(start, end-snap.HistorySpan+1)
		}
	}
	var rows []Activity
	var err error
	switch {
	case c.Tron:
		// The owner transaction feed is needed even when adding only a TRC-20:
		// contract calls supply the receipts carrying its Approval events.
		if snap.HistorySpan > 0 {
			start = max(start, end-snap.HistorySpan+1)
		}
		pageCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		original := start
		var boundary int64
		rows, boundary, err = c.tronHistoryPage(pageCtx, owner, start, end, snap, true)
		pageTimedOut := pageCtx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded)
		cancel()
		if err != nil {
			// Only narrow a page that outgrew its own time or size budget.
			// Provider cooldowns and access failures apply to every width.
			if ctx.Err() == nil && end > start && snap.TronReverse == nil && (pageTimedOut || errors.Is(err, errHistoryRangeTooLarge)) {
				snap.HistorySpan = max(int64(1), (end-start+1)/2)
			}
			return nil, err
		}
		start = boundary
		if start <= end && original != start {
			snap.HistorySpan = end - start + 1
		} else if start <= end && snap.HistorySpan > 0 {
			snap.HistorySpan = min(span, snap.HistorySpan*2)
		}
		if !native {
			rows = slices.DeleteFunc(rows, func(r Activity) bool { return r.Asset == "native" })
		}
	case c.historyWindow() > 0:
		// SQD scans in ascending order and returns a coverage watermark for
		// empty gaps. Persist its disjoint prefix until it meets the live range.
		var last int64
		rows, last, err = c.sqdAccountPage(ctx, owner, prefix+1, end, nil, native)
		if err == nil {
			if snap.HistoryPrefixes == nil {
				snap.HistoryPrefixes = make(map[string]int64)
			}
			for _, k := range keys {
				if last == end {
					snap.HistoryStarts[k] = floor
					delete(snap.HistoryPrefixes, k)
				} else {
					snap.HistoryPrefixes[k] = last
				}
			}
		}
		return rows, err
	default:
		if native {
			var oldest int64
			rows, snap.HistoryNativePage, oldest, err = c.blockscoutRange(ctx, owner, start, end, snap.HistoryNativePage, true)
			if err != nil {
				return nil, err
			}
			// A descending native-address page either identifies the next older
			// block or reaches the end of that native transaction index.
			snap.HistoryStarts["native"] = max(floor, oldest+1)
		}
		var logs []Activity
		original := start
		for {
			logs, err = c.evmTokenRange(ctx, owner, start, end)
			smaller, limited := reducedLogSpan(ctx, err, end-start+1, span)
			if !limited {
				break
			}
			start = end - smaller + 1
		}
		if err == nil && start != original {
			snap.HistorySpan = end - start + 1
		} else if err == nil && snap.HistorySpan > 0 {
			// Probe a larger range again after the narrower retry succeeds.
			snap.HistorySpan = min(int64(10000), snap.HistorySpan*2)
		}
		rows = append(rows, logs...)
	}
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if c.Tron || k != "native" {
			snap.HistoryStarts[k] = start
		}
	}
	return rows, nil
}
