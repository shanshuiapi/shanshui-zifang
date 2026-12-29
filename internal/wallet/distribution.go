package wallet

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	// contracts/ShanshuiDistribution.sol, solc 0.8.30, Paris, optimizer 200,
	// metadata hash disabled. The local EVM test recompiles and checks the runtime.
	distributionRuntimeSHA256 = "c5e522aa0ffce38f6ceec520beab3854aaf9a80faf3d4aeb320fc2814e702458"
	maxDistributionRows       = 100
	distributionApprove       = "approve"
	distributionTransfer      = "transfer"
	distributionRevoke        = "revoke"
)

// Distribution belongs to a single transaction. Preserve the group order, even
// when two payments have the same address and amount. Notes stay in the task.
type Distribution struct {
	Kind, Contract string
	Rows           []BatchItem `json:",omitempty"`
}

// Compute a conservative initial group size before requesting an allowance.
// Keep these exact rows through approval, final gas simulation and distribution.
func (c node) distributionGasLimit(ctx context.Context) (uint64, error) {
	var head struct{ GasLimit string }
	if err := c.rpcCall(ctx, "eth_getBlockByNumber", []any{"latest", false}, &head); err != nil {
		return 0, err
	}
	limit, err := hexutil.DecodeUint64(head.GasLimit)
	if err != nil || limit < 200_000 {
		return 0, errors.New("无法确定分发交易的区块 Gas 上限")
	}
	return limit, nil
}

func distributionGroupSize(limit uint64) int {
	// Reserve 100k base gas and 100k per fresh recipient, including padding.
	return int(min(uint64(maxDistributionRows), (limit-100_000)/100_000))
}

func (c node) distributionAllowance(ctx context.Context, from, contract string) (*big.Int, error) {
	return c.callUint(ctx, bscUSDT.Contract, abiCall("dd62ed3e", common.HexToAddress(from).Bytes(), common.HexToAddress(contract).Bytes()))
}

// The caller can always revoke an existing approval, even if the spender code
// has disappeared. Grants and transfers require the pinned runtime on BSC.
func (c node) distributionDraft(ctx context.Context, from, contract string, rows []BatchItem, revoke bool, gasLimit uint64) (*draft, *Distribution, error) {
	sender, _, err := recipient(from, false)
	if err != nil {
		return nil, nil, err
	}
	spender, _, err := recipient(contract, false)
	if err != nil || spender == sender || strings.EqualFold(spender, bscUSDT.Contract) {
		return nil, nil, errors.New("分发合约地址无效")
	}
	if c.ID != "bsc" || c.ChainID != 56 || c.Tron {
		return nil, nil, errors.New("合约分发仅支持 BSC USDT")
	}
	dist := &Distribution{Kind: distributionRevoke, Contract: spender}
	if !revoke {
		if err := c.verifyDistributor(ctx, spender); err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 || len(rows) > maxDistributionRows {
			return nil, nil, errors.New("合约分发每组须为 1 至 100 笔")
		}
		dist.Kind = distributionTransfer
		for _, row := range rows {
			dist.Rows = append(dist.Rows, BatchItem{To: row.To, Amount: row.Amount})
		}
	}
	total, data, err := dist.encode(sender)
	if err != nil {
		return nil, nil, err
	}
	allowance, err := c.distributionAllowance(ctx, sender, spender)
	if err != nil {
		return nil, nil, err
	}
	if revoke {
		if allowance.Sign() == 0 {
			return nil, nil, errors.New("该分发合约的授权额度已为零")
		}
	} else {
		balance, err := c.evmBalance(ctx, sender, bscUSDT)
		if err != nil {
			return nil, nil, err
		}
		if balance.Cmp(total) < 0 {
			return nil, nil, errors.New("USDT 余额不足以支付本组金额")
		}
		switch {
		case allowance.Sign() == 0:
			dist.Kind = distributionApprove
			data = abiCall("095ea7b3", common.HexToAddress(spender).Bytes(), total.Bytes())
		case allowance.Cmp(total) != 0:
			return nil, nil, errors.New("已有授权与本组金额不一致，请先撤销剩余授权")
		}
	}
	intent := Intent{Network: c.ID, Asset: bscUSDT.key(), From: sender, To: spender, Amount: display(total, bscUSDT.Decimals)}
	d, err := c.priceDistribution(ctx, intent, dist.target(), data, gasLimit)
	if err != nil {
		return nil, nil, err
	}
	return d, dist, nil
}

func (c node) verifyDistributor(ctx context.Context, contract string) error {
	var code string
	if err := c.rpcCall(ctx, "eth_getCode", []any{contract, "latest"}, &code); err != nil {
		return err
	}
	b, err := hexutil.Decode(code)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != distributionRuntimeSHA256 {
		return errors.New("分发合约与山水发布的代码不匹配，已停止授权和付款")
	}
	return nil
}

func (dist *Distribution) target() common.Address {
	if dist.Kind == distributionTransfer {
		return common.HexToAddress(dist.Contract)
	}
	return common.HexToAddress(bscUSDT.Contract)
}

func (dist *Distribution) encode(from string) (*big.Int, []byte, error) {
	spender, raw, err := recipient(dist.Contract, false)
	if err != nil || spender != dist.Contract || strings.EqualFold(spender, from) || strings.EqualFold(spender, bscUSDT.Contract) {
		return nil, nil, errors.New("分发合约地址无效")
	}
	if dist.Kind == distributionRevoke && len(dist.Rows) == 0 {
		return new(big.Int), abiCall("095ea7b3", raw, nil), nil
	}
	if (dist.Kind != distributionApprove && dist.Kind != distributionTransfer) || len(dist.Rows) == 0 || len(dist.Rows) > maxDistributionRows {
		return nil, nil, errors.New("分发明细无效")
	}
	// ABI for distribute((address,uint256)[]): one dynamic argument whose
	// elements are static pairs, so there are no offsets inside the array.
	data := abiCall("1c378573", []byte{32}, []byte{byte(len(dist.Rows))})
	total := new(big.Int)
	for _, row := range dist.Rows {
		to, address, err := recipient(row.To, false)
		if err != nil || to == spender || strings.EqualFold(to, bscUSDT.Contract) || strings.EqualFold(to, from) {
			return nil, nil, errors.New("分组中包含无效的收款地址")
		}
		amount, err := parseAmount(row.Amount, bscUSDT.Decimals)
		if err != nil {
			return nil, nil, err
		}
		total.Add(total, amount)
		if total.BitLen() > 256 {
			return nil, nil, errors.New("分组总金额超出代币范围")
		}
		data = append(data, abiCall("", address, amount.Bytes())...)
	}
	if dist.Kind == distributionApprove {
		data = abiCall("095ea7b3", raw, total.Bytes())
	}
	return total, data, nil
}

func (c node) priceDistribution(ctx context.Context, intent Intent, target common.Address, data []byte, gasLimit uint64) (*draft, error) {
	nonce, err := c.nonce(ctx, intent.From, "pending")
	if err != nil {
		return nil, err
	}
	opts := map[string]string{"from": intent.From, "to": target.Hex(), "value": "0x0", "data": hexutil.Encode(data)}
	estimate, err := c.quantity(ctx, "eth_estimateGas", []any{opts})
	if err != nil {
		return nil, err
	}
	if !estimate.IsUint64() || estimate.Uint64() < 21_000 || estimate.Uint64() > 10_000_000 {
		return nil, errors.New("分发交易 Gas 估算异常，请核对分组")
	}
	gas := (estimate.Uint64()*12 + 9) / 10
	if gas > gasLimit {
		return nil, errors.New("预计 Gas 超过当前区块上限，请先核对剩余授权并缩小分组")
	}
	tx, err := c.pricedTransfer(ctx, nonce, gas, target, new(big.Int), data)
	if err != nil {
		return nil, err
	}
	fee := tx.Cost()
	balance, err := c.evmBalance(ctx, intent.From, c.native())
	if err != nil {
		return nil, err
	}
	if balance.Cmp(fee) < 0 {
		return nil, errors.New("BNB 余额不足以支付本次手续费")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	quote := Quote{Intent: intent, Fee: display(fee, 18) + " BNB", FeeDetail: fmt.Sprintf("Gas 上限 %d", gas), Expires: time.Now().Add(time.Minute).UnixMilli()}
	return &draft{Quote: quote, unsigned: raw, nonce: nonce}, nil
}

func (c node) signDistribution(d *draft, dist *Distribution, key *ecdsa.PrivateKey) ([]byte, string, error) {
	bad := errors.New("待签分发交易与授权内容不一致")
	if d == nil || dist == nil || key == nil || c.ID != "bsc" || c.ChainID != 56 || c.Tron ||
		d.Network != c.ID || d.Asset != bscUSDT.key() || d.From != crypto.PubkeyToAddress(key.PublicKey).Hex() ||
		d.To != dist.Contract || d.Expires <= nowMS() {
		return nil, "", bad
	}
	amount, expected, err := dist.encode(d.From)
	if err != nil || display(amount, bscUSDT.Decimals) != d.Amount {
		return nil, "", bad
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(d.unsigned); err != nil {
		return nil, "", err
	}
	if tx.Type() != types.LegacyTxType || tx.Protected() || tx.To() == nil || *tx.To() != dist.target() ||
		tx.Value().Sign() != 0 || tx.Nonce() != d.nonce || tx.Gas() < 21_000 || tx.Gas() > 12_000_000 ||
		tx.GasPrice().Sign() <= 0 || display(tx.Cost(), 18)+" BNB" != d.Fee || !bytes.Equal(tx.Data(), expected) {
		return nil, "", bad
	}
	signed, err := types.SignTx(&tx, types.LatestSignerForChainID(big.NewInt(c.ChainID)), key)
	if err != nil {
		return nil, "", err
	}
	raw, err := signed.MarshalBinary()
	return raw, signed.Hash().Hex(), err
}

// Consume distinct transfer logs in execution order. Binance-Peg USDT can emit
// additional Approval events as each transferFrom decrements the allowance.
func (n Network) distributionPaid(e Entry, logs []chainLog) string {
	dist := e.Distribution
	if n.ID != "bsc" || n.ChainID != 56 || e.Network != n.ID || e.Asset != bscUSDT.key() || e.To != dist.Contract {
		return "unverified"
	}
	total, _, err := dist.encode(e.From)
	if err != nil || display(total, bscUSDT.Decimals) != e.Amount {
		return "unverified"
	}
	if dist.Kind != distributionTransfer {
		from, raw, err := recipient(e.From, false)
		if err != nil || from != e.From {
			return "unverified"
		}
		// approve and revoke each result in a single event from the fixed token.
		if len(logs) != 1 {
			return "unverified"
		}
		approval := logs[0]
		spender := common.HexToAddress(dist.Contract)
		if len(approval.Topics) != 3 || !strings.EqualFold(approval.Address, bscUSDT.Contract) ||
			!strings.EqualFold(approval.Topics[0], "0x"+approvalTopic) ||
			!strings.EqualFold(approval.Topics[1], common.BytesToHash(raw).Hex()) ||
			!strings.EqualFold(approval.Topics[2], common.BytesToHash(spender.Bytes()).Hex()) ||
			!strings.EqualFold(approval.Data, common.BigToHash(total).Hex()) {
			return "unverified"
		}
		return "confirmed"
	}
	next := 0
	for i, l := range logs {
		if len(l.Topics) == 0 || !strings.EqualFold(l.Topics[0], "0x"+transferTopic) || !strings.EqualFold(l.Address, bscUSDT.Contract) {
			continue
		}
		if next >= len(dist.Rows) {
			return "unverified"
		}
		row := dist.Rows[next]
		amount, err := parseAmount(row.Amount, bscUSDT.Decimals)
		if err != nil || !n.hasTransferLog(bscUSDT.Contract, e.From, row.To, amount, logs[i:i+1]) {
			return "unverified"
		}
		next++
	}
	if next != len(dist.Rows) {
		return "unverified"
	}
	return "confirmed"
}
