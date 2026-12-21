package wallet

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
)

// A confirmed timestamp may contain more transactions than fit in one
// paced scan. Keep only unfinished history references in the encrypted
// snapshot. Payment and rental checks always query their own receipts.
type tronReceiptPage struct {
	Start, End int64
	Pending    map[string]int64
	Assets     []Asset
	reverse    bool
}

// Prefer whole time ranges. If the boundary itself is dense, finish its
// outstanding hashes on the next pass before moving the coverage cursor.
func (p *tronReceiptPage) selectRows(rows []Activity, receipts map[string]int64) []Activity {
	const perPass = 16
	if p == nil || len(receipts) <= perPass {
		return rows
	}
	ids := slices.Collect(maps.Keys(receipts))
	slices.SortFunc(ids, func(a, b string) int {
		order := cmp.Compare(receipts[a], receipts[b])
		if p.reverse {
			order = -order
		}
		return cmp.Or(order, cmp.Compare(a, b))
	})
	// Tatum may omit times until receipt lookup. Keep the entire interval
	// open in that case, even when some of the entries have timestamps.
	if receipts[ids[0]] > 0 && receipts[ids[len(ids)-1]] > 0 {
		boundary := receipts[ids[perPass-1]]
		if p.reverse {
			p.Start = boundary
		} else {
			p.End = boundary
		}
		rows = slices.DeleteFunc(rows, func(row Activity) bool { return row.At < p.Start || row.At > p.End })
	}
	for _, id := range ids[perPass:] {
		at := receipts[id]
		delete(receipts, id)
		if at == 0 || at >= p.Start && at <= p.End {
			if p.Pending == nil {
				p.Pending = make(map[string]int64)
			}
			p.Pending[id] = at
		}
	}
	return rows
}

func (c node) tronHistoryPage(ctx context.Context, owner string, start, end int64, snap *Snapshot, reverse bool) ([]Activity, int64, error) {
	page := tronReceiptPage{Start: start, End: end, reverse: reverse}
	prior := snap.TronForward
	if reverse {
		prior = snap.TronReverse
	}
	var rows []Activity
	var err error
	if prior != nil && prior.Start >= start && prior.End <= end && slices.Equal(prior.Assets, c.Assets) &&
		(reverse && prior.End == end || !reverse && prior.Start == start) {
		page.Start, page.End = prior.Start, prior.End
		remaining := maps.Clone(prior.Pending)
		page.selectRows(nil, remaining)
		rows, err = c.tronReceiptRows(ctx, owner, page.Start, page.End, nil, remaining)
	} else {
		rows, err = c.tronIndexRange(ctx, owner, start, end, &page)
	}
	if err != nil {
		return nil, 0, err
	}
	var pending *tronReceiptPage
	if len(page.Pending) > 0 {
		for id := range page.Pending {
			if !validBlockHash(id) {
				return nil, 0, errors.New("波场索引返回无效的交易编号")
			}
		}
		page.Assets = c.Assets
		pending = &page
	}
	if reverse {
		snap.TronReverse = pending
		if pending != nil {
			return rows, end + 1, nil
		}
		return rows, page.Start, nil
	}
	snap.TronForward = pending
	if pending != nil {
		return rows, start - 1, nil
	}
	return rows, page.End, nil
}
