package wallet

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// Tatum v3 uses a different envelope and opaque `next` cursors. Only the cursor
// is copied into the next request to the pinned origin, never a provider-supplied URL.
func tatumTronPages[T any](ctx context.Context, c node, path string, q url.Values, visit func(T) error) error {
	q.Del("next")
	seen := map[string]bool{}
	for {
		var page struct {
			Transactions []T
			Next         string
		}
		if err := c.json(ctx, "GET", c.indexer+path+"?"+q.Encode(), nil, &page); err != nil {
			return err
		}
		if page.Transactions == nil {
			return errors.New("Tatum 未返回有效的交易记录")
		}
		for _, t := range page.Transactions {
			if err := visit(t); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		if seen[page.Next] {
			return errors.New("Tatum 交易分页未推进")
		}
		seen[page.Next] = true
		q.Set("next", page.Next)
	}
}

func (c node) tatumTronRange(ctx context.Context, owner string, start, end int64, page *tronReceiptPage) ([]Activity, error) {
	q := url.Values{"onlyConfirmed": {"true"}, "orderBy": {"block_timestamp,asc"}, "minTimestamp": {strconv.FormatInt(start, 10)}, "maxTimestamp": {strconv.FormatInt(end, 10)}}
	p := "/transaction/account/" + url.PathEscape(owner)
	var rows []Activity
	receipts := map[string]int64{}
	// Both providers' cursors are confirmed block timestamps. The v3 account list
	// need not include block time; resolve it once per block, not from the signed transaction timestamp.
	times := map[int64]int64{}
	err := tatumTronPages(ctx, c, p, q, func(t struct {
		indexedTronTx
		RawData                     indexedTronRaw
		BlockNumber, BlockTimestamp int64
	}) error {
		if t.ID == "" || t.BlockNumber <= 0 || len(t.RawData.Contract) == 0 {
			return errors.New("Tatum 返回的交易缺少编号或区块信息")
		}
		at := t.BlockTimestamp
		if at == 0 {
			at = times[t.BlockNumber]
			if at == 0 {
				var b tronBlock
				if err := c.post(ctx, "/walletsolidity/getblockbynum", map[string]int64{"num": t.BlockNumber}, &b); err != nil {
					return err
				}
				if b.Header.Raw.Number != t.BlockNumber || b.Header.Raw.Timestamp <= 0 {
					return errors.New("Tatum 返回的区块不匹配")
				}
				at = b.Header.Raw.Timestamp
				times[t.BlockNumber] = at
			}
		}
		if at >= start && at <= end {
			t.At, t.Raw = at, t.RawData
			rows = append(rows, t.nativeTransfers(c.Network, owner, receipts)...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, asset := range c.Assets[1:] {
		q.Set("contractAddress", asset.Contract)
		err = tatumTronPages(ctx, c, p+"/trc20", q, func(t struct {
			ID        string `json:"txID"`
			TokenInfo struct{ Address string }
		}) error {
			if t.ID == "" || t.TokenInfo.Address == "" {
				return errors.New("Tatum 返回的代币记录缺少交易编号或合约")
			}
			if t.TokenInfo.Address == asset.Contract {
				if _, ok := receipts[t.ID]; !ok {
					receipts[t.ID] = 0
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	rows = page.selectRows(rows, receipts)
	return c.tronReceiptRows(ctx, owner, start, end, rows, receipts)
}
