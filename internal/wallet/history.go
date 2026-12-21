package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
)

func (c node) history(ctx context.Context, owner string) ([]Activity, error) {
	var snap Snapshot
	_, _, err := c.scanHistory(ctx, owner, &snap)
	return snap.History, err
}
func amountText(raw string, a Asset) (string, bool) {
	v, ok := new(big.Int).SetString(raw, 10)
	if !ok || v.Sign() < 0 || v.BitLen() > 256 {
		return "", false
	}
	return display(v, a.Decimals), true
}

var errLogRangeLimit = errors.New("代币日志查询范围或结果数量超过节点限制")

// Providers reuse RPC error codes for rate limits and pruning. Only an
// explicit limit on this log query should split its block interval.
func isLogRangeLimit(message string) bool {
	s := strings.ToLower(message)
	if strings.Contains(s, "range") && (strings.Contains(s, "limit") || strings.Contains(s, "too large") || strings.Contains(s, "too wide") || strings.Contains(s, "maximum") || strings.Contains(s, "exceed")) {
		return true
	}
	for _, marker := range []string{"limit the query to", "query returned more than", "too many results", "too many logs", "result limit exceeded", "response size exceeded", "blocks per query", "maximum allowed number of requested blocks"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// The caller retains either the oldest or newest edge of the original range.
// A single-block refusal remains an error and leaves the coverage cursor open.
func reducedLogSpan(ctx context.Context, err error, width, cap int64) (int64, bool) {
	if ctx.Err() != nil || width <= 1 || !errors.Is(err, errLogRangeLimit) {
		return 0, false
	}
	return min(cap, max(int64(1), width/2)), true
}
func (c node) evmRange(ctx context.Context, owner string, start, end int64) ([]Activity, error) {
	var rows []Activity
	if c.indexer != "" {
		// Blockscout pages backwards by (block_number, transaction index).
		// Seek above every real index in the last requested block, so a wallet
		// catching up after downtime need not traverse pages newer than end.
		query := "?block_number=" + strconv.FormatInt(end, 10) + "&index=2147483647"
		native, _, _, err := c.blockscoutRange(ctx, owner, start, end, query, false)
		if err != nil {
			return nil, err
		}
		rows = native
	}
	tokens, err := c.evmTokenRange(ctx, owner, start, end)
	if err != nil {
		return nil, err
	}
	return append(rows, tokens...), nil
}

// The first page crossing the lower bound can be resumed for the next older
// range. The cursor is always applied to this account on the pinned origin.
func (c node) blockscoutRange(ctx context.Context, owner string, start, end int64, query string, onePage bool) ([]Activity, string, int64, error) {
	if query != "" && !strings.HasPrefix(query, "?") {
		return nil, "", 0, errors.New("已保存的交易索引分页位置无效")
	}
	var rows []Activity
	base := c.indexer + "/api/v2/addresses/" + url.PathEscape(owner) + "/transactions"
	seen := map[string]bool{query: true}
	for {
		var page struct {
			Items []struct {
				Hash, Value, Timestamp, Status string
				Block                          *int64 `json:"block_number"`
				From, To                       struct{ Hash string }
			}
			Next map[string]json.RawMessage `json:"next_page_params"`
		}
		if err := c.json(ctx, "GET", base+query, nil, &page); err != nil {
			return nil, "", 0, err
		}
		if page.Items == nil {
			return nil, "", 0, errors.New("交易索引返回异常")
		}
		var older int64
		last := end
		for _, t := range page.Items {
			if t.Block == nil {
				if t.Status == "pending" {
					continue
				}
				return nil, "", 0, errors.New("交易索引记录缺少区块高度")
			}
			block := *t.Block
			if block <= 0 || block > end {
				continue
			}
			if block > last {
				return nil, "", 0, errors.New("交易索引未按区块倒序返回")
			}
			last = block
			if block < start {
				older = max(older, block)
				continue
			}
			if !strings.EqualFold(t.From.Hash, owner) && !strings.EqualFold(t.To.Hash, owner) {
				continue
			}
			v, ok := amountText(t.Value, c.native())
			at, err := time.Parse(time.RFC3339Nano, t.Timestamp)
			if !ok || err != nil || at.UnixMilli() <= 0 || !validBlockHash(t.Hash) {
				return nil, "", 0, errors.New("交易索引返回了无效金额、时间或交易哈希")
			}
			if v == "0" {
				continue
			}
			state := "confirmed"
			if t.Status == "error" {
				state = "failed"
			}
			rows = append(rows, Activity{Hash: t.Hash, From: t.From.Hash, To: t.To.Hash, Asset: "native", Amount: v, State: state, At: at.UnixMilli(), Height: block})
		}
		if older > 0 || len(page.Next) == 0 {
			return rows, query, older, nil
		}
		params := url.Values{}
		for k, v := range page.Next {
			var text string
			if json.Unmarshal(v, &text) != nil {
				text = string(v)
			}
			params.Set(k, text)
		}
		next := "?" + params.Encode()
		if seen[next] {
			return nil, "", 0, errors.New("交易索引分页未推进")
		}
		if onePage {
			// A page may end part way through this block. Until the next page
			// proves otherwise the boundary block itself is still outstanding.
			return rows, next, last, nil
		}
		seen[next] = true
		query = next
	}
}

func (c node) evmTokenRange(ctx context.Context, owner string, start, end int64) ([]Activity, error) {
	var rows []Activity
	if len(c.Assets) < 2 {
		return rows, nil
	}
	contracts := []string{}
	for _, a := range c.Assets[1:] {
		contracts = append(contracts, a.Contract)
	}
	topicOwner := "0x" + strings.Repeat("0", 24) + strings.ToLower(owner[2:])
	times := map[string]int64{}
	for _, topics := range [][]any{{[]string{"0x" + transferTopic, "0x" + approvalTopic}, topicOwner}, {"0x" + transferTopic, nil, topicOwner}} {
		var logs []struct {
			Address, Data, TransactionHash, LogIndex, BlockNumber string
			Topics                                                []string
			Removed                                               bool
		}
		filter := map[string]any{"fromBlock": hexutil.EncodeUint64(uint64(start)), "toBlock": hexutil.EncodeUint64(uint64(end)), "address": contracts, "topics": topics}
		if err := c.rpcCall(ctx, "eth_getLogs", []any{filter}, &logs); err != nil {
			return nil, err
		}
		if logs == nil {
			return nil, errors.New("节点未返回日志列表")
		}
		for _, l := range logs {
			match, err := c.trackedEVMEvent(owner, l.Address, l.Topics, l.Data)
			if err != nil {
				return nil, err
			}
			if !match {
				continue
			}
			block, err := hexutil.DecodeUint64(l.BlockNumber)
			idx, e := hexutil.DecodeUint64(l.LogIndex)
			if err != nil || e != nil || idx > math.MaxInt || l.Removed || block < uint64(start) || block > uint64(end) || !validBlockHash(l.TransactionHash) {
				return nil, errors.New("代币日志缺少有效的确认区块或交易位置")
			}
			r, ok := decodedEvent(c.Network, owner, l.TransactionHash, 0, int64(block), int(idx), l.Address, l.Topics, l.Data)
			if !ok {
				return nil, errors.New("无法解码已匹配的代币日志")
			}
			at, ok := times[l.BlockNumber]
			if !ok {
				var h struct{ Timestamp string }
				if err := c.rpcCall(ctx, "eth_getBlockByNumber", []any{l.BlockNumber, false}, &h); err != nil {
					return nil, err
				}
				t, err := hexutil.DecodeUint64(h.Timestamp)
				if err != nil || t == 0 || t > math.MaxInt64/1000 {
					return nil, errors.New("代币日志的区块时间无效")
				}
				at = int64(t) * 1000
				times[l.BlockNumber] = at
			}
			r.At = at
			rows = append(rows, r)
		}
	}
	return rows, nil
}
func tronBase58(addr string) string {
	if strings.HasPrefix(addr, "T") {
		return addr
	}
	a, err := address.HexToAddress(addr)
	if err != nil || len(a) != 21 {
		return ""
	}
	return a.String()
}

type tronPage[T any] struct {
	Success bool
	Data    []T
	Meta    struct{ Fingerprint string }
}

func tronPages[T any](ctx context.Context, c node, base string, params url.Values, visit func(T)) error {
	seen := map[string]bool{}
	for {
		var page tronPage[T]
		if err := c.json(ctx, "GET", base+"?"+params.Encode(), nil, &page); err != nil {
			return err
		}
		if !page.Success || page.Data == nil {
			return errors.New("波场索引暂不可用")
		}
		for _, v := range page.Data {
			visit(v)
		}
		next := page.Meta.Fingerprint
		if next == "" {
			return nil
		}
		if seen[next] {
			return errors.New("波场索引分页未推进")
		}
		seen[next] = true
		params.Set("fingerprint", next)
	}
}

type indexedTronTx struct {
	ID  string `json:"txID"`
	At  int64  `json:"block_timestamp"`
	Ret []struct {
		Result string `json:"contractRet"`
	}
	Raw indexedTronRaw `json:"raw_data"`
}
type indexedTronRaw struct {
	Contract []struct {
		Type      string
		Parameter struct {
			Value struct {
				Owner       string `json:"owner_address"`
				To          string `json:"to_address"`
				OwnerBase58 string `json:"ownerAddressBase58"`
				ToBase58    string `json:"toAddressBase58"`
				Contract    string `json:"contract_address"`
				Amount      json.Number
			}
		}
	}
}

func (c node) tronRange(ctx context.Context, owner string, start, end int64) ([]Activity, error) {
	return c.tronIndexRange(ctx, owner, start, end, nil)
}

func (c node) tronIndexRange(ctx context.Context, owner string, start, end int64, page *tronReceiptPage) ([]Activity, error) {
	if c.api.provider == tatumProvider {
		return c.tatumTronRange(ctx, owner, start, end, page)
	}
	base := c.indexer + "/v1/accounts/" + url.PathEscape(owner) + "/transactions"
	params := url.Values{"only_confirmed": {"true"}, "limit": {"200"}, "order_by": {"block_timestamp,asc"}, "min_timestamp": {strconv.FormatInt(start, 10)}, "max_timestamp": {strconv.FormatInt(end, 10)}}
	var rows []Activity
	receipts := map[string]int64{}
	err := tronPages(ctx, c, base, params, func(t indexedTronTx) {
		if t.At >= start && t.At <= end {
			rows = append(rows, t.nativeTransfers(c.Network, owner, receipts)...)
		}
	})
	if err != nil {
		return nil, err
	}
	type transfer struct {
		ID    string                   `json:"transaction_id"`
		At    int64                    `json:"block_timestamp"`
		Token struct{ Address string } `json:"token_info"`
	}
	for _, a := range c.Assets[1:] {
		params.Del("fingerprint")
		params.Set("contract_address", a.Contract)
		err = tronPages(ctx, c, base+"/trc20", params, func(t transfer) {
			if t.Token.Address == a.Contract && t.At >= start && t.At <= end {
				receipts[t.ID] = t.At
			}
		})
		if err != nil {
			return nil, err
		}
	}
	rows = page.selectRows(rows, receipts)
	return c.tronReceiptRows(ctx, owner, start, end, rows, receipts)
}

func (t indexedTronTx) nativeTransfers(n Network, owner string, receipts map[string]int64) []Activity {
	var rows []Activity
	for i, k := range t.Raw.Contract {
		v := k.Parameter.Value
		from, to := tronBase58(v.Owner), tronBase58(v.To)
		if from == "" {
			from = v.OwnerBase58
		}
		if to == "" {
			to = v.ToBase58
		}
		if k.Type == "TriggerSmartContract" && from == owner {
			// Tatum v3 may omit the called contract. The confirmed receipt will filter for tracked assets.
			if _, err := n.asset(tronBase58(v.Contract)); err == nil || (n.api.provider == tatumProvider && v.Contract == "") {
				receipts[t.ID] = t.At
			}
		}
		if k.Type != "TransferContract" || (from != owner && to != owner) || from == "" || to == "" {
			continue
		}
		amount, ok := amountText(v.Amount.String(), n.native())
		if !ok {
			continue
		}
		state := "confirmed"
		if len(t.Ret) <= i || t.Ret[i].Result != "SUCCESS" {
			state = "failed"
		}
		event := ""
		if i > 0 {
			event = strconv.Itoa(i)
		}
		rows = append(rows, Activity{Hash: t.ID, From: from, To: to, Amount: amount, Asset: "native", State: state, At: t.At, Height: t.At, Event: event})
	}
	return rows
}

func (c node) tronReceiptRows(ctx context.Context, owner string, start, end int64, rows []Activity, receipts map[string]int64) ([]Activity, error) {
	for hash, at := range receipts {
		var receipt struct {
			ID, Result string
			BlockTime  int64 `json:"blockTimeStamp"`
			Receipt    struct{ Result string }
			Log        []chainLog
		}
		if err := c.readTronReceipt(ctx, hash, &receipt); err != nil {
			return nil, err
		}
		if receipt.ID != hash {
			return nil, fmt.Errorf("波场确认回执尚未就绪")
		}
		if receipt.Result == "FAILED" || receipt.Receipt.Result != "" && receipt.Receipt.Result != "SUCCESS" {
			continue
		}
		if at == 0 {
			at = receipt.BlockTime
			if at <= 0 {
				return nil, errors.New("确认回执缺少区块时间")
			}
			if at < start || at > end {
				continue
			}
		}
		for i, l := range receipt.Log {
			addr := strings.TrimPrefix(l.Address, "0x")
			if len(addr) == 40 {
				addr = "41" + addr
			}
			if r, ok := decodedEvent(c.Network, owner, hash, at, at, i, tronBase58(addr), l.Topics, l.Data); ok {
				rows = append(rows, r)
			}
		}
	}
	return rows, nil
}
