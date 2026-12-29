package wallet

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

type tronAccount struct {
	Address  string
	Balance  int64
	Resource struct {
		Delegated   int64 `json:"acquired_delegated_frozen_balance_for_energy"`
		DelegatedV2 int64 `json:"acquired_delegated_frozenV2_balance_for_energy"`
	} `json:"account_resource"`
}

func (a tronAccount) receivedEnergyStake() int64 {
	return a.Resource.Delegated + a.Resource.DelegatedV2
}

func (c node) account(ctx context.Context, addr string) (tronAccount, error) {
	var out tronAccount
	err := c.post(ctx, "/wallet/getaccount", map[string]any{"address": addr, "visible": true}, &out)
	if err == nil && (out.Address != "" && out.Address != addr || out.Balance < 0) {
		err = errors.New("节点返回了不匹配的账户")
	}
	return out, err
}

func (c node) tokenBalance(ctx context.Context, from string, a Asset) (*big.Int, error) {
	owner, _ := address.Base58ToAddress(from)
	// An address can receive tokens before activation. Use the deployed contract
	// as the simulated caller; the balance argument remains the wallet address.
	r, err := c.simulate(ctx, a.Contract, a.Contract, "balanceOf(address)", abiCall("", owner[1:]))
	if err != nil {
		return nil, err
	}
	if len(r.Constant) != 1 || len(r.Constant[0]) != 64 {
		return nil, errors.New("TRC-20 余额返回格式错误")
	}
	v, ok := new(big.Int).SetString(r.Constant[0], 16)
	if !ok {
		return nil, errors.New("TRC-20 余额无效")
	}
	return v, nil
}

type tronBlock struct {
	ID     string `json:"blockID"`
	Header struct {
		Raw struct{ Number, Timestamp int64 } `json:"raw_data"`
	} `json:"block_header"`
}

func (c node) head(ctx context.Context, confirmed bool) (tronBlock, error) {
	var b tronBlock
	p := "/wallet/getnowblock"
	if confirmed {
		p = "/walletsolidity/getnowblock"
	}
	err := c.post(ctx, p, struct{}{}, &b)
	if err == nil && (b.Header.Raw.Timestamp <= 0 || b.Header.Raw.Number <= 0 || len(b.ID) != 64) {
		err = errors.New("无法读取 TRON 区块头")
	}
	return b, err
}

func (c node) feeParams(ctx context.Context) (map[string]int64, error) {
	var v struct {
		ChainParameter []struct {
			Key   string
			Value int64
		}
	}
	if err := c.post(ctx, "/wallet/getchainparameters", struct{}{}, &v); err != nil {
		return nil, err
	}
	m := map[string]int64{}
	for _, p := range v.ChainParameter {
		m[p.Key] = p.Value
	}
	for _, k := range []string{"getEnergyFee", "getTransactionFee", "getCreateAccountFee", "getCreateNewAccountFeeInSystemContract", "getCreateNewAccountBandwidthRate", "getMaxFeeLimit"} {
		if v, present := m[k]; !present || v < 0 {
			return nil, fmt.Errorf("节点缺少有效的费用参数 %s", k)
		}
	}
	return m, nil
}
func tronContract(a Asset, from, to string, amt *big.Int) (*core.Transaction_Contract, error) {
	owner, err := address.Base58ToAddress(from)
	if err != nil {
		return nil, err
	}
	dest, err := address.Base58ToAddress(to)
	if err != nil || len(dest) != 21 {
		return nil, errors.New("TRON 收款地址无效")
	}
	var message proto.Message
	kind := core.Transaction_Contract_TransferContract
	if a.Contract == "" {
		if !amt.IsInt64() {
			return nil, errors.New("TRX 金额超出范围")
		}
		message = &core.TransferContract{OwnerAddress: owner, ToAddress: dest, Amount: amt.Int64()}
	} else {
		contract, err := address.Base58ToAddress(a.Contract)
		if err != nil {
			return nil, err
		}
		kind = core.Transaction_Contract_TriggerSmartContract
		message = &core.TriggerSmartContract{OwnerAddress: owner, ContractAddress: contract, Data: abiCall("a9059cbb", dest[1:], amt.Bytes())}
	}
	param, err := anypb.New(message)
	if err != nil {
		return nil, err
	}
	return &core.Transaction_Contract{Type: kind, Parameter: param}, nil
}

// A quote is local to one planning pass. A rental and its estimated token
// payment can use the same checked block, prices and payer snapshot.
type tronQuoteInputs struct {
	blockID   []byte
	at        int64
	params    map[string]int64
	payer     tronAccount
	resources TronResources
}

func (c node) tronInputs(ctx context.Context, from string) (*tronQuoteInputs, error) {
	block, err := c.head(ctx, false)
	if err != nil {
		return nil, err
	}
	now := nowMS()
	timestamp := block.Header.Raw.Timestamp
	if timestamp < now-90000 || timestamp > now+30000 {
		return nil, errors.New("TRON 节点区块或本机时间过旧，请刷新")
	}
	blockID, err := hex.DecodeString(block.ID)
	if err != nil || int64(binary.BigEndian.Uint64(blockID[:8])) != block.Header.Raw.Number {
		return nil, errors.New("TRON 引用区块无效")
	}
	params, err := c.feeParams(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := c.account(ctx, from)
	if err != nil {
		return nil, err
	}
	res, err := c.tronResources(ctx, from)
	if err != nil {
		return nil, err
	}
	return &tronQuoteInputs{blockID: blockID, at: now, params: params, payer: owner, resources: res}, nil
}

func (c node) tronDraft(ctx context.Context, intent Intent, a Asset, amount *big.Int, allowRental bool) (*draft, error) {
	inputs, err := c.tronInputs(ctx, intent.From)
	if err != nil {
		return nil, err
	}
	if inputs.payer.Address == "" {
		return nil, errors.New("TRON 账户尚未激活，请先接收 TRX")
	}
	tx, err := c.prepareTronTransfer(ctx, intent, a, amount)
	if err != nil {
		return nil, err
	}
	d, err := inputs.draft(tx, allowRental)
	if err == nil && allowRental && c.ID == "tron" && a.Contract == tronUSDT.Contract && tx.energy > inputs.resources.Energy {
		d.rentalInputs = &pairedRentalInputs{source: c, tronQuoteInputs: inputs}
	}
	return d, err
}

type tronTransfer struct {
	intent     Intent
	contract   *core.Transaction_Contract
	native     *big.Int
	energy     int64
	newAccount bool
}

func (c node) prepareTronTransfer(ctx context.Context, intent Intent, a Asset, amount *big.Int) (*tronTransfer, error) {
	contract, err := tronContract(a, intent.From, intent.To, amount)
	if err != nil {
		return nil, err
	}
	tx := &tronTransfer{intent: intent, contract: contract, native: new(big.Int)}
	if a.Contract == "" {
		tx.native.Set(amount)
		dest, err := c.account(ctx, intent.To)
		if err != nil {
			return nil, err
		}
		tx.newAccount = dest.Address == ""
		return tx, nil
	}
	balance, err := c.tokenBalance(ctx, intent.From, a)
	if err != nil {
		return nil, err
	}
	if balance.Cmp(amount) < 0 {
		return nil, errors.New("代币余额不足")
	}
	dest, _ := address.Base58ToAddress(intent.To)
	sim, err := c.simulate(ctx, intent.From, a.Contract, "transfer(address,uint256)", abiCall("", dest[1:], amount.Bytes()))
	if err != nil {
		return nil, err
	}
	if sim.Energy <= 0 || sim.Energy > 1_000_000_000 {
		return nil, errors.New("无法估算此次转账能量")
	}
	// Mainnet USD₮ returns false even on success. Its Transfer event identifies the actual movement.
	if c.ID == "tron" && a.Contract == tronUSDT.Contract {
		if !c.hasTransferLog(a.Contract, intent.From, intent.To, amount, sim.Logs) {
			return nil, errors.New("USDT 模拟未返回与本次转账匹配的 Transfer 事件")
		}
	} else if len(sim.Constant) > 0 && len(sim.Constant[0]) == 64 && strings.Trim(sim.Constant[0], "0") == "" {
		return nil, errors.New("代币合约拒绝转账")
	}
	tx.energy = sim.Energy
	return tx, nil
}

func (in *tronQuoteInputs) draft(tx *tronTransfer, allowRental bool) (*draft, error) {
	if in.payer.Address != tx.intent.From {
		return nil, errors.New("节点返回了不匹配的账户")
	}
	raw := &core.TransactionRaw{RefBlockBytes: in.blockID[6:8], RefBlockHash: in.blockID[8:16], Timestamp: in.at, Expiration: in.at + 120000, Contract: []*core.Transaction_Contract{tx.contract}}
	params, res, energy := in.params, in.resources, tx.energy
	if energy > 0 {
		limit := new(big.Int).Mul(big.NewInt((energy*12+9)/10), big.NewInt(params["getEnergyFee"]))
		if !limit.IsInt64() || limit.Int64() > params["getMaxFeeLimit"] {
			return nil, errors.New("所需能量超过网络费用限制")
		}
		raw.FeeLimit = limit.Int64()
	}
	// java-tron charges the signed wire size plus its transaction result allowance.
	bandwidth := int64(proto.Size(&core.Transaction{RawData: raw, Signature: [][]byte{make([]byte, 65)}}) + 64)
	bandFee := new(big.Int)
	if tx.newAccount {
		bandFee.SetInt64(params["getCreateNewAccountFeeInSystemContract"])
		if new(big.Int).Mul(big.NewInt(bandwidth), big.NewInt(params["getCreateNewAccountBandwidthRate"])).Cmp(big.NewInt(res.StakedBandwidth)) > 0 {
			bandFee.Add(bandFee, big.NewInt(params["getCreateAccountFee"]))
		}
	} else if res.StakedBandwidth < bandwidth && res.FreeBandwidth < bandwidth {
		bandFee.Mul(big.NewInt(bandwidth), big.NewInt(params["getTransactionFee"]))
	}
	cost := new(big.Int).Mul(big.NewInt(max(0, energy-res.Energy)), big.NewInt(params["getEnergyFee"]))
	cost.Add(cost, bandFee)
	shortTRX := new(big.Int).Add(tx.native, cost).Cmp(big.NewInt(in.payer.Balance)) > 0
	if shortTRX && (!allowRental || energy <= res.Energy) {
		return nil, errors.New("TRX 余额不足以支付金额和预计资源费")
	}
	detail := fmt.Sprintf("预计带宽 %d", bandwidth)
	if tx.newAccount {
		detail += " · 含新账户激活费"
	}
	if energy > 0 {
		detail += fmt.Sprintf(" · 合约费用限额 %s TRX", display(big.NewInt(raw.FeeLimit), 6))
	}
	wire, err := proto.Marshal(raw)
	if err != nil {
		return nil, err
	}
	// Include the signed contract ceiling and the bandwidth cost if free bandwidth runs out.
	ceiling := new(big.Int).Mul(big.NewInt(bandwidth), big.NewInt(params["getTransactionFee"]))
	if ceiling.Cmp(bandFee) < 0 {
		ceiling.Set(bandFee)
	}
	ceiling.Add(ceiling, big.NewInt(raw.FeeLimit))
	return &draft{Quote: Quote{Intent: tx.intent, FeeCeiling: display(ceiling, 6), Fee: display(cost, 6) + " TRX", FeeDetail: detail, Tron: &TronEstimate{Resources: res, Energy: energy, ShortTRX: shortTRX}, Expires: in.at + 60000}, unsigned: wire, txExpires: raw.Expiration}, nil
}
func (c node) signTron(d *draft, key *ecdsa.PrivateKey) ([]byte, string, error) {
	var raw core.TransactionRaw
	if err := proto.Unmarshal(d.unsigned, &raw); err != nil {
		return nil, "", err
	}
	a, err := c.asset(d.Asset)
	if err != nil {
		return nil, "", err
	}
	amount, err := parseAmount(d.Amount, a.Decimals)
	if err != nil {
		return nil, "", err
	}
	contract, err := tronContract(a, d.From, d.To, amount)
	if err != nil {
		return nil, "", err
	}
	if c.ID != d.Network || address.PubkeyToAddress(key.PublicKey).String() != d.From || len(raw.Contract) != 1 || !proto.Equal(contract, raw.Contract[0]) || raw.Expiration != d.txExpires || raw.Expiration <= time.Now().UnixMilli() {
		return nil, "", errors.New("TRON 待签内容已失效或不匹配")
	}
	hash := sha256.Sum256(d.unsigned)
	sig, err := crypto.Sign(hash[:], key)
	if err != nil {
		return nil, "", err
	}
	wire, err := proto.Marshal(&core.Transaction{RawData: &raw, Signature: [][]byte{sig}})
	return wire, hex.EncodeToString(hash[:]), err
}
func (c node) tronReceipt(ctx context.Context, e *Entry) (string, error) {
	var r struct {
		ID, Result  string
		BlockNumber int64
		Fee         json.RawMessage
		Receipt     tronResourceReceipt
		Log         []chainLog
	}
	if err := c.readTronReceipt(ctx, e.Hash, &r); err != nil {
		return "", err
	}
	if r.ID != "" {
		if !strings.EqualFold(r.ID, e.Hash) || r.BlockNumber <= 0 {
			return "", errors.New("TRON 回执不匹配")
		}
		state := c.tronPaymentResult(*e, r.Result, r.Receipt.Result, r.Log)
		if e.TaskID != "" && (state == "confirmed" || state == "failed") {
			e.BatchFee = r.Receipt.networkFee(r.Fee, e.Asset == "native")
			if e.Asset == tronUSDT.key() {
				e.BatchResources = r.Receipt.paymentResources(e.BatchFee)
			}
		}
		return state, nil
	}
	if e.Expires > 0 && nowMS() > e.Expires {
		b, err := c.head(ctx, true)
		if err != nil {
			return "", err
		}
		if b.Header.Raw.Timestamp > e.Expires {
			return "expired", nil
		}
	}
	return "unknown", nil
}

// Native TRX transfers have no VM execution. Their zero-valued receipt
// result may be absent or DEFAULT. For TRC-20 a successful transfer also
// needs its matching event. Never retry inconsistent or unknown outcomes.
func (n Network) tronPaymentResult(e Entry, result, execution string, logs []chainLog) string {
	if result != "" && result != "SUCESS" && result != "SUCCESS" && result != "FAILED" {
		return "unverified"
	}
	success := execution == "SUCCESS"
	noVM := execution == "" || execution == "DEFAULT"
	if e.Asset == "native" && (len(logs) > 0 || !noVM && !success) {
		return "unverified"
	}
	if result == "FAILED" {
		if success || len(logs) > 0 {
			return "unverified"
		}
		if e.Asset == "native" && noVM {
			return "failed"
		}
		_, known := core.Transaction_ResultContractResult_value[execution]
		if !known || noVM || execution == "UNKNOWN" {
			return "unverified"
		}
		return "failed"
	}
	if !success && !(e.Asset == "native" && noVM) {
		return "unverified"
	}
	return n.paid(e, logs)
}

func (c node) broadcast(ctx context.Context, raw []byte, id string) error {
	ctx = withWalletPriority(ctx, priorityBroadcast)
	if c.Tron {
		var r struct {
			Result     bool
			Code, Txid string
		}
		if err := c.post(ctx, "/wallet/broadcasthex", map[string]string{"transaction": hex.EncodeToString(raw)}, &r); err != nil {
			return err
		}
		if !r.Result {
			return fmt.Errorf("TRON 节点未接受广播（%s）", r.Code)
		}
		if r.Txid != "" && !strings.EqualFold(r.Txid, id) {
			return errors.New("TRON 节点回报的交易编号不匹配")
		}
		return nil
	}
	var hash string
	if err := c.rpcCall(ctx, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, &hash); err != nil {
		return err
	}
	if !strings.EqualFold(hash, id) {
		return errors.New("节点回报的交易编号不匹配")
	}
	return nil
}
