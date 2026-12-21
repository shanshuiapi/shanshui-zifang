package wallet

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A rental can replace an earlier delegation between two account reads. In that
// case verify the order of the actual contracts in the relevant solid blocks.
type batchRentalBlock struct {
	ID     string `json:"blockID"`
	Header struct {
		Raw struct {
			Number, Timestamp int64
			ParentHash        string
		} `json:"raw_data"`
	} `json:"block_header"`
	Transactions []struct {
		ID  string `json:"txID"`
		Ret []struct{ ContractRet, Ret string }
		Raw struct {
			Contract []struct {
				Type      string
				Parameter struct {
					Value struct {
						Owner           string `json:"owner_address"`
						To              string `json:"to_address"`
						Receiver        string `json:"receiver_address"`
						Resource        json.RawMessage
						Amount, Balance json.RawMessage
					}
				}
			}
		} `json:"raw_data"`
	}
}

func (b batchRentalBlock) matches(height int64, first int64, previous tronBlockRef) bool {
	id, err := hex.DecodeString(b.ID)
	if err != nil || len(id) != 32 || int64(binary.BigEndian.Uint64(id[:8])) != height || b.Header.Raw.Number != height {
		return false
	}
	if previous.id == "" {
		return b.Header.Raw.Timestamp == first
	}
	return b.Header.Raw.Timestamp > previous.at && (height != previous.height+1 || strings.EqualFold(b.Header.Raw.ParentHash, previous.id))
}

type tronBlockRef struct {
	id         string
	height, at int64
}

const maxRenewalBlocks = 12

// A quiet account may resume hours later. Bound work by the blocks containing
// account transactions instead of treating the time since payment as expiry.
func (c node) rentalBlockHeights(ctx context.Context, owner, rent string, first, tip tronBlockRef) ([]int64, map[string]int64, error) {
	if tip.height-first.height < maxRenewalBlocks {
		heights := make([]int64, tip.height-first.height+1)
		for i := range heights {
			heights[i] = first.height + int64(i)
		}
		return heights, nil, nil
	}
	type indexed struct {
		ID          string `json:"txID"`
		BlockNumber int64
	}
	var txs []indexed
	start, end := strconv.FormatInt(first.at, 10), strconv.FormatInt(tip.at, 10)
	incomplete := errors.New("租金后的账户交易索引不完整，请在钱包的 API 节点设置中更换索引服务，核对原租单及后续付款记录")
	if c.api.provider == tatumProvider {
		var page struct {
			Transactions []indexed
			Next         string
		}
		params := url.Values{"onlyConfirmed": {"true"}, "orderBy": {"block_timestamp,asc"}, "minTimestamp": {start}, "maxTimestamp": {end}}
		if err := c.json(ctx, "GET", c.indexer+"/transaction/account/"+url.PathEscape(owner)+"?"+params.Encode(), nil, &page); err != nil {
			return nil, nil, err
		}
		if page.Next != "" {
			return nil, nil, incomplete
		}
		txs = page.Transactions
	} else {
		var page tronPage[indexed]
		params := url.Values{"only_confirmed": {"true"}, "limit": {"200"}, "order_by": {"block_timestamp,asc"}, "min_timestamp": {start}, "max_timestamp": {end}}
		if err := c.json(ctx, "GET", c.indexer+"/v1/accounts/"+url.PathEscape(owner)+"/transactions?"+params.Encode(), nil, &page); err != nil {
			return nil, nil, err
		}
		if !page.Success || page.Meta.Fingerprint != "" {
			return nil, nil, incomplete
		}
		txs = page.Data
	}
	heights := map[int64]bool{first.height: true, tip.height: true}
	ids := make(map[string]int64, len(txs))
	for _, tx := range txs {
		id := strings.ToLower(tx.ID)
		if !validBlockHash(id) || ids[id] != 0 || tx.BlockNumber < first.height || tx.BlockNumber > tip.height {
			return nil, nil, incomplete
		}
		ids[id] = tx.BlockNumber
		heights[tx.BlockNumber] = true
	}
	if ids[rent] != first.height {
		return nil, nil, incomplete
	}
	if len(heights) > maxRenewalBlocks {
		return nil, nil, errors.New("租金后的账户交易分布在过多区块，请核对后续付款和委托记录，向租赁服务商确认原租单是否仍有效")
	}
	return slices.Sorted(maps.Keys(heights)), ids, nil
}

// Count only incoming ENERGY after the exact rental. Charge each subsequent
// withdrawal to fresh stake first, even when that provider also had old stake.
type batchDelegations struct {
	seen  map[string]bool
	fresh map[string]int64
}

func (d batchDelegations) apply(block batchRentalBlock, from string, row BatchRow, indexed map[string]int64) bool {
	for _, tx := range block.Transactions {
		id := strings.ToLower(tx.ID)
		height, known := indexed[id]
		if known {
			if height != block.Header.Raw.Number {
				return false
			}
			delete(indexed, id)
		}
		if !d.seen[row.RentalHash] && id != row.RentalHash {
			continue
		}
		if len(tx.Raw.Contract) != 1 {
			return false
		}
		contract := tx.Raw.Contract[0]
		value := contract.Parameter.Value
		owner := tronBase58(value.Owner)
		success := len(tx.Ret) == 1 && tx.Ret[0].ContractRet == "SUCCESS" &&
			(tx.Ret[0].Ret == "" || tx.Ret[0].Ret == "SUCESS" || tx.Ret[0].Ret == "SUCCESS")
		if id == row.RentalHash {
			var paid int64
			amount, err := parseAmount(row.RentalAmount, 6)
			if d.seen[id] || !success || contract.Type != "TransferContract" || owner != from || tronBase58(value.To) != row.RentalAddress ||
				err != nil || !amount.IsInt64() || json.Unmarshal(value.Amount, &paid) != nil || amount.Int64() != paid {
				return false
			}
			d.seen[id] = true
			continue
		}
		// A later rent or spend by this account makes the delivery ambiguous.
		if owner == from {
			return false
		}
		if contract.Type != "DelegateResourceContract" && contract.Type != "UnDelegateResourceContract" || tronBase58(value.Receiver) != from {
			continue
		}
		if len(value.Resource) == 0 || string(value.Resource) == `"BANDWIDTH"` || string(value.Resource) == "0" {
			continue
		}
		var balance int64
		if string(value.Resource) != `"ENERGY"` && string(value.Resource) != "1" || !success || !validBlockHash(id) || d.seen[id] ||
			indexed != nil && !known || json.Unmarshal(value.Balance, &balance) != nil || balance <= 0 {
			return false
		}
		if _, _, err := recipient(owner, true); err != nil {
			return false
		}
		d.seen[id] = true
		if contract.Type == "UnDelegateResourceContract" {
			// A withdrawal of pre-existing stake is not a failed delivery.
			if d.fresh[owner] > 0 {
				d.fresh[owner] = max(0, d.fresh[owner]-balance)
			}
		} else {
			if d.fresh[owner] > math.MaxInt64-balance {
				return false
			}
			d.fresh[owner] += balance
		}
	}
	return d.seen[row.RentalHash]
}

func (c node) renewedBatchEnergy(ctx context.Context, t BatchTask, row BatchRow, required int64) (bool, error) {
	if required <= 0 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	fresh, err := c.batchRentalDelegations(ctx, t, row)
	if errors.Is(err, errWithdrawnDelegation) || errors.Is(err, errInvalidDelegation) {
		return false, row.unverifiedDelegation(err)
	}
	if err != nil || len(fresh) == 0 {
		return false, err
	}
	ok, err := c.liveBatchEnergy(ctx, t.From, fresh, required)
	if errors.Is(err, errInvalidDelegation) {
		return false, row.unverifiedDelegation(err)
	}
	if err != nil {
		return false, fmt.Errorf("查询当前能量委托失败，请检查 API 节点。%w", err)
	}
	return ok, nil
}

// Allow recent blocks to settle before reporting contradictory records.
func (row BatchRow) unverifiedDelegation(err error) error {
	if row.RentalPaidAt > 0 && nowMS()-row.RentalPaidAt <= 180_000 {
		return nil
	}
	return err
}

// A zero balance alone cannot distinguish a late delivery from a withdrawal.
// Only a complete scan of confirmed changes can report errWithdrawnDelegation.
func (c node) batchRentalDelegations(ctx context.Context, t BatchTask, row BatchRow) (map[string]int64, error) {
	if !c.Tron || t.Mode != "rent" || t.Network != c.ID || t.From == "" || t.PendingHash != "" || t.FeeReview ||
		row.State != "energy" || row.Hash != "" || !validBlockHash(row.RentalHash) {
		return nil, nil
	}
	// Earlier fixed-price tasks recorded the rental terms only on the task.
	if row.RentalAddress == "" && row.RentalAmount == "" && len(t.Tiers) == 0 {
		row.RentalAddress, row.RentalAmount = t.RentalAddress, t.RentalAmount
	}
	if row.RentalAddress == "" || row.RentalAmount == "" {
		return nil, nil
	}
	var receipt struct {
		ID, Result                  string
		BlockNumber, BlockTimeStamp int64
		Receipt                     *tronResourceReceipt
		Log                         []chainLog
	}
	if err := c.readTronReceipt(ctx, row.RentalHash, &receipt); err != nil {
		return nil, fmt.Errorf("读取租金回执失败，请检查 API 节点。%w", err)
	}
	rent := Entry{Activity: Activity{Asset: "native"}}
	now := nowMS()
	if !strings.EqualFold(receipt.ID, row.RentalHash) || receipt.BlockNumber <= 0 || receipt.BlockTimeStamp <= 0 || receipt.BlockTimeStamp > now+30_000 ||
		receipt.Receipt == nil || c.tronPaymentResult(rent, receipt.Result, receipt.Receipt.Result, receipt.Log) != "confirmed" {
		return nil, row.unverifiedDelegation(errors.New("租金回执缺少确认区块、时间或成功记录，请更换 API 节点核对原租金交易"))
	}
	var tip batchRentalBlock
	if err := c.post(ctx, "/walletsolidity/getnowblock", struct{}{}, &tip); err != nil {
		return nil, fmt.Errorf("读取确认区块失败，请检查 API 节点。%w", err)
	}
	if tip.Header.Raw.Number < receipt.BlockNumber || tip.Header.Raw.Timestamp < receipt.BlockTimeStamp || tip.Header.Raw.Timestamp > now+30_000 {
		return nil, row.unverifiedDelegation(errors.New("确认节点的区块时间或高度与租金回执不符，请更换 API 节点核对原租金交易"))
	}
	row.RentalHash = strings.ToLower(row.RentalHash)
	first := tronBlockRef{height: receipt.BlockNumber, at: receipt.BlockTimeStamp}
	last := tronBlockRef{height: tip.Header.Raw.Number, at: tip.Header.Raw.Timestamp}
	heights, indexed, err := c.rentalBlockHeights(ctx, t.From, row.RentalHash, first, last)
	if err != nil {
		return nil, fmt.Errorf("核对租金后的账户交易失败，请检查 API 节点。%w", err)
	}
	delegations := batchDelegations{seen: map[string]bool{}, fresh: map[string]int64{}}
	var previous tronBlockRef
	for _, height := range heights {
		var block batchRentalBlock
		if height == last.height {
			block = tip
		} else if err := c.post(ctx, "/walletsolidity/getblockbynum", map[string]int64{"num": height}, &block); err != nil {
			return nil, fmt.Errorf("读取租金相关确认区块失败，请检查 API 节点。%w", err)
		}
		if !block.matches(height, first.at, previous) || !delegations.apply(block, t.From, row, indexed) {
			return nil, row.unverifiedDelegation(errors.New("租金或委托交易与确认区块不符，或付款账户已有后续支出，请核对原租单及后续付款记录"))
		}
		previous = tronBlockRef{id: block.ID, height: height, at: block.Header.Raw.Timestamp}
	}
	if len(indexed) > 0 {
		return nil, row.unverifiedDelegation(errors.New("账户交易索引与确认区块不一致，请更换 API 节点核对原租单及后续付款记录"))
	}
	if len(delegations.fresh) > 4 {
		return nil, errInvalidDelegation
	}
	// apply creates a key only for a new grant. A later withdrawal leaves
	// the key at zero; an old withdrawal by itself never creates a key.
	for _, amount := range delegations.fresh {
		if amount > 0 {
			return delegations.fresh, nil
		}
	}
	if len(delegations.fresh) > 0 {
		return nil, errWithdrawnDelegation
	}
	return nil, nil
}

var (
	errInvalidDelegation   = errors.New("节点返回的能量委托或资源数据无法核验，请检查 API 节点和原租单")
	errWithdrawnDelegation = errors.New("本笔租金后的新增能量委托已撤回，请向租赁服务商核对原租单")
)

func (c node) liveBatchEnergy(ctx context.Context, receiver string, fresh map[string]int64, required int64) (bool, error) {
	var stake int64
	for owner, amount := range fresh {
		if amount == 0 {
			continue
		}
		// A withdrawal visible only on the full node may already have consumed
		// fresh stake. Old balances from the same owner must not mask it.
		var confirmed int64
		for _, path := range []string{"/walletsolidity/getdelegatedresourcev2", "/wallet/getdelegatedresourcev2"} {
			var resources struct {
				DelegatedResource []struct {
					From, To string
					Energy   int64 `json:"frozen_balance_for_energy"`
				}
			}
			if err := c.post(ctx, path, map[string]any{"fromAddress": owner, "toAddress": receiver, "visible": true}, &resources); err != nil {
				return false, err
			}
			var balance int64
			for _, grant := range resources.DelegatedResource {
				if tronBase58(grant.From) != owner || tronBase58(grant.To) != receiver || grant.Energy < 0 || grant.Energy > math.MaxInt64-balance {
					return false, errInvalidDelegation
				}
				balance += grant.Energy
			}
			if balance < amount || balance < confirmed {
				return false, nil
			}
			confirmed = balance
		}
		if amount > math.MaxInt64-stake {
			return false, errInvalidDelegation
		}
		stake += amount
	}
	var res struct{ EnergyLimit, EnergyUsed, TotalEnergyLimit, TotalEnergyWeight int64 }
	if err := c.post(ctx, "/wallet/getaccountresource", map[string]any{"address": receiver, "visible": true}, &res); err != nil {
		return false, err
	}
	if min(res.EnergyUsed, res.EnergyLimit) < 0 || min(res.TotalEnergyLimit, res.TotalEnergyWeight) <= 0 {
		return false, errInvalidDelegation
	}
	if res.EnergyLimit-res.EnergyUsed < required {
		return false, nil
	}
	// Delegated stake is in SUN. Count only whole TRX of new weight and
	// compare the energy ratio exactly, without overflowing int64 products.
	capacity := new(big.Int).Mul(big.NewInt(stake/1_000_000), big.NewInt(res.TotalEnergyLimit))
	need := new(big.Int).Mul(big.NewInt(required), big.NewInt(res.TotalEnergyWeight))
	return capacity.Cmp(need) >= 0, nil
}
