package wallet

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func nativeAsset(symbol string, decimals int) Asset { return Asset{Symbol: symbol, Decimals: decimals} }

const bscPublicRPC = "https://bsc-rpc.publicnode.com"

var (
	ethUSDT      = Asset{"USDT", 6, "0xdAC17F958D2ee523a2206206994597C13D831ec7", "Tether USD", "Tether"}
	tronUSDT     = Asset{"USDT", 6, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "Tether USD", "Tether"}
	bscUSDT      = Asset{"USDT", 18, "0x55d398326f99059fF775485246999027B3197955", "Binance-Peg BSC-USD", "Binance-Peg"}
	polygonUSDT0 = Asset{"USDT0", 6, "0xc2132D05D31c914a87C6611C10748AEb04B58e8F", "USDT0", "USDT0"}
	baseUSDC     = Asset{"USDC", 6, "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", "USD Coin", "Circle"}
	sepoliaUSDC  = Asset{"USDC", 6, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "测试 USDC", "测试代币"}
	baseTestUSDC = Asset{"USDC", 6, "0x036CbD53842c5426634e7929541eC2318f3dCF7e", "测试 USDC", "测试代币"}
)
var networks = []Network{
	{ID: "ethereum", Name: "Ethereum", Native: "ETH", ChainID: 1, Assets: []Asset{nativeAsset("ETH", 18), ethUSDT}, rpc: "https://ethereum-rpc.publicnode.com", indexer: "https://eth.blockscout.com"},
	{ID: "base", Name: "Base", Native: "ETH", ChainID: 8453, Assets: []Asset{nativeAsset("ETH", 18)}, rpc: "https://mainnet.base.org", indexer: "https://portal.sqd.dev/datasets/base-mainnet"},
	{ID: "tron", Name: "波场 TRON", Native: "TRX", ChainID: 728126428, Tron: true, Assets: []Asset{nativeAsset("TRX", 6), tronUSDT}, rpc: "https://api.trongrid.io", indexer: "https://api.trongrid.io"},
	{ID: "sepolia", Name: "Ethereum Sepolia", Native: "ETH", ChainID: 11155111, Test: true, Assets: []Asset{nativeAsset("ETH", 18)}, rpc: "https://ethereum-sepolia-rpc.publicnode.com", indexer: "https://eth-sepolia.blockscout.com"},
	{ID: "base-sepolia", Name: "Base Sepolia", Native: "ETH", ChainID: 84532, Test: true, Assets: []Asset{nativeAsset("ETH", 18)}, rpc: "https://sepolia.base.org", indexer: "https://base-sepolia.blockscout.com"},
	{ID: "nile", Name: "波场 TRON Nile", Native: "TRX", ChainID: 3448148188, Tron: true, Test: true, Assets: []Asset{nativeAsset("TRX", 6), {"USDT", 6, "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "测试 USDT", "测试代币"}}, rpc: "https://nile.trongrid.io", indexer: "https://nile.trongrid.io"},
	{ID: "bsc", Name: "BNB Smart Chain (BSC)", Native: "BNB", ChainID: 56, Assets: []Asset{nativeAsset("BNB", 18), bscUSDT}, rpc: bscPublicRPC, indexer: "https://portal.sqd.dev/datasets/binance-mainnet"},
	{ID: "polygon", Name: "Polygon PoS", Native: "POL", ChainID: 137, Assets: []Asset{nativeAsset("POL", 18), polygonUSDT0}, rpc: "https://polygon-bor-rpc.publicnode.com", indexer: "https://portal.sqd.dev/datasets/polygon-mainnet"},
}

// Sources and deployment references are recorded in docs/wallet.md. Only a
// pinned (network, contract) can carry one of these source descriptions.
var suggestions = map[string][]Asset{
	"base":    {{"USDT", 6, "0xfde4C96c8593536E31F229EA8f37b2ADa2699bb2", "桥接 USDT", "Base 标准桥"}, baseUSDC},
	"sepolia": {sepoliaUSDC}, "base-sepolia": {baseTestUSDC},
}

type CustomNetwork struct {
	Name, Native, RPC string
	ChainID           int64
}

func (p CustomNetwork) network() Network {
	return Network{ID: customID(p.ChainID), Name: p.Name, Native: p.Native, ChainID: p.ChainID, Assets: []Asset{nativeAsset(p.Native, 18)}, rpc: p.RPC}
}
func (s *Session) availableNetworks() []Network {
	ns := slices.Clone(s.catalog)
	d := s.vault.data
	for _, custom := range d.Networks {
		ns = append(ns, custom.network())
	}
	for i, n := range ns {
		ns[i] = s.configuredNetwork(n, d.APISettings[n.ID])
		if extra := d.Tokens[n.ID]; len(extra) > 0 {
			assets := slices.Clone(n.Assets)
			for _, token := range extra {
				// A saved import may now be part of the built-in catalog.
				if _, err := n.asset(token.key()); err != nil {
					assets = append(assets, token)
				}
			}
			ns[i].Assets = assets
		}
	}
	return ns
}
func (s *Session) useNetwork(id string) {
	previous := s.network.ID
	ns := s.availableNetworks()
	s.network = ns[0]
	for _, n := range ns {
		if n.ID == id {
			s.network = n
			break
		}
	}
	if s.network.ID != previous {
		s.clearSingleUse()
	}
	s.draft = nil
	s.preview = nil
}

func (d *accountState) migrateAssets() bool {
	if d.AssetVersion != 0 {
		return false
	}
	d.AssetVersion = 1
	d.Tokens = map[string][]Asset{"base": {baseUSDC}, "sepolia": {sepoliaUSDC}, "base-sepolia": {baseTestUSDC}}
	legacy := map[string]map[string]string{}
	for _, n := range networks {
		ids := map[string]string{}
		for _, a := range append(slices.Clone(n.Assets), d.Tokens[n.ID]...) {
			ids[a.Symbol] = a.key()
		}
		legacy[n.ID] = ids
	}
	for key, snap := range d.Cache {
		network := key
		if _, suffix, ok := strings.Cut(key, "/"); ok {
			network = suffix
		}
		ids := legacy[network]
		for sym, bal := range snap.Balances {
			if id := ids[sym]; id != "" && id != sym {
				delete(snap.Balances, sym)
				snap.Balances[id] = bal
			}
		}
		for i := range snap.History {
			if id := ids[snap.History[i].Asset]; id != "" {
				snap.History[i].Asset = id
			}
		}
		d.Cache[key] = snap
	}
	for i := range d.Payments {
		p := &d.Payments[i]
		if id := legacy[p.Network][p.Asset]; id != "" {
			p.Asset = id
		}
	}
	return true
}

func customID(chain int64) string { return "evm-" + strconv.FormatInt(chain, 10) }
func (s *Session) addNetwork(ctx context.Context, q Command) (View, error) {
	name, native := strings.TrimSpace(q.Name), strings.TrimSpace(q.Native)
	id, err := strconv.ParseInt(q.Chain, 10, 64)
	if err != nil || id < 1 {
		return View{}, errors.New("请输入有效的 Chain ID")
	}
	if !validLabel(name, 60) || !validLabel(native, 16) {
		return View{}, errors.New("请输入有效的网络名称与手续费币种")
	}
	for _, n := range s.availableNetworks() {
		if id == n.ChainID {
			return View{}, errors.New("该网络已在列表中")
		}
	}
	u, err := url.Parse(strings.TrimSpace(q.RPC))
	if err != nil || u.Hostname() == "" || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return View{}, errors.New("请输入有效的 HTTPS RPC 地址")
	}
	config := CustomNetwork{name, native, u.String(), id}
	c := node{config.network(), s.client}
	if err = c.verify(ctx); err != nil {
		return View{}, err
	}
	// Receipts and nonce reconciliation depend on the finalized block tag.
	var finalized struct{ Number string }
	if err = c.rpcCall(ctx, "eth_getBlockByNumber", []any{"finalized", false}, &finalized); err != nil {
		return View{}, err
	}
	if _, err := hexutil.DecodeUint64(finalized.Number); err != nil {
		return View{}, errors.New("此 RPC 无法提供确认区块，请更换节点")
	}
	if err = s.vault.change(func(d *accountState) { d.Networks = append(d.Networks, config); d.LastNetwork = c.ID }); err != nil {
		return View{}, err
	}
	s.market.next = 0
	s.useNetwork(c.ID)
	return s.view()
}
