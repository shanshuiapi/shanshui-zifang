package wallet

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Endpoints and authentication belong to the selected network, not to the route's HTTP client.
// The monitor also uses this resolved value; exported wallet views never include credentials.
type apiEndpoints struct {
	provider, jsonRPC, solidity, key string
	standby                          apiPreset
	asBackup                         bool
}
type walletAPIConfig struct {
	Provider        string
	Key             string `json:",omitempty"`
	Fallback        string `json:",omitempty"`
	RPC, IndexerURL string `json:",omitempty"`
}
type APIChoice struct {
	ID, Name, URL, Indexer, KeyService string
	RequireKey                         bool
	Fallbacks                          []string `json:",omitempty"`
}
type APISettings struct {
	Selected                      string
	HasKey                        bool
	Choices                       []APIChoice
	Fallback, Active              string     `json:",omitempty"`
	RPC, IndexerURL               string     `json:",omitempty"`
	RetryAt, IndexRetryAt         int64      `json:",omitempty"`
	RetryReason, IndexRetryReason string     `json:",omitempty"`
	Usage                         []APIUsage `json:",omitempty"`
}

type apiPreset struct {
	id, name, rpc, jsonRPC, solidity, indexer, indexName, keyService string
	requireKey                                                       bool
}

const (
	gridProvider       = "trongrid"
	publicNodeProvider = "publicnode"
	tatumProvider      = "tatum"
	customProvider     = "custom"
	tatumHistory       = "https://api.tatum.io/v3/tron"
)

func apiPresets(n Network) []apiPreset {
	first := apiPreset{id: "default", rpc: n.rpc, indexer: n.indexer}
	var alternatives []apiPreset
	switch n.ID {
	case "tron":
		first.id, first.name, first.indexName, first.keyService = gridProvider, "TronGrid", "TronGrid", "TronGrid"
		alternatives = []apiPreset{
			{id: publicNodeProvider, name: "PublicNode", rpc: "https://tron-rpc.publicnode.com", jsonRPC: "https://tron-evm-rpc.publicnode.com", solidity: "https://tron-solidity-rpc.publicnode.com", indexer: n.indexer, indexName: "TronGrid", keyService: "TronGrid"},
			{id: tatumProvider, name: "Tatum", rpc: "https://tron-mainnet.gateway.tatum.io", indexer: tatumHistory, indexName: "Tatum", keyService: "Tatum", requireKey: true},
			{id: customProvider, name: "自定义", indexName: "自定义"},
		}
	case "ethereum", "sepolia", "polygon":
		first.name = "PublicNode"
		slug := map[string]string{"ethereum": "ethereum-mainnet", "sepolia": "ethereum-sepolia", "polygon": "polygon-mainnet"}[n.ID]
		alternatives = []apiPreset{{id: tatumProvider, name: "Tatum", rpc: "https://" + slug + ".gateway.tatum.io", keyService: "Tatum"}}
	case "base", "base-sepolia":
		first.name = "Base 官方"
		alternatives = []apiPreset{{id: publicNodeProvider, name: "PublicNode", rpc: "https://" + n.ID + "-rpc.publicnode.com"}}
	case "bsc":
		first.name = "PublicNode"
		alternatives = []apiPreset{{id: "bnbchain", name: "BNB Chain 官方", rpc: "https://bsc-dataseed.bnbchain.org"}}
	default:
		return nil
	}
	if !n.Tron {
		if n.ID == "bsc" || n.ID == "polygon" {
			alternatives = append(alternatives, apiPreset{id: customProvider, name: "自定义"})
		}
		first.indexName = "Blockscout"
		if n.historyWindow() > 0 {
			first.indexName = "SQD"
		}
		for i := range alternatives {
			alternatives[i].indexer = n.indexer
			alternatives[i].indexName = first.indexName
		}
	}
	return append([]apiPreset{first}, alternatives...)
}

func (n *Network) useAPI(p apiPreset, key string) {
	n.rpc, n.indexer = p.rpc, p.indexer
	n.api = apiEndpoints{provider: p.id, jsonRPC: p.jsonRPC, solidity: p.solidity, key: key}
}

func (p apiPreset) fallbacks(choices []apiPreset) []string {
	var ids []string
	for _, other := range choices {
		if other.id != p.id && other.rpc != p.rpc && other.indexer == p.indexer && other.id != customProvider && p.id != customProvider && !other.requireKey {
			ids = append(ids, other.id)
		}
	}
	return ids
}

func (n Network) standbyNetwork() Network {
	p := n.api.standby
	key := ""
	if n.Tron && p.keyService == "TronGrid" {
		key = n.api.key
	}
	n.useAPI(p, key)
	n.api.asBackup = true
	return n
}

func (n Network) readyStandby() (Network, bool) {
	if n.api.standby.id == "" {
		return Network{}, false
	}
	other := n.standbyNetwork()
	return other, !other.rpcBlocked()
}

// Pick one endpoint for a complete read/quote round, including chain ID
// verification. Never transparently replay a request on a second service.
func (n Network) preferredRPC() Network {
	if n.api.standby.id != "" && n.rpcBlocked() {
		if other, ok := n.readyStandby(); ok {
			return other
		}
	}
	return n
}

// Rerun only the read phase, and only when this RPC actually went into
// cooldown. An unavailable index shared by both nodes cannot be fixed here.
func (n Network) canSwitchRPC(err error) bool {
	if n.api.standby.id == "" || !interruptedNodeRequest(err) && !errors.Is(err, errAPIDailyLimit) {
		return false
	}
	return n.preferredRPC().api.asBackup
}

// Each attempt must verify the chain itself. Signing and broadcasting stay
// outside this helper so a lost reply can never start a second payment.
func readOnRPC[T any](ctx context.Context, c node, read func(node) (T, error)) (T, error) {
	c.Network = c.preferredRPC()
	result, err := read(c)
	if err != nil && ctx.Err() == nil && c.canSwitchRPC(err) {
		c.Network = c.standbyNetwork()
		return read(c)
	}
	return result, err
}

// Resolve both endpoints from the same base catalog. A fallback can change
// the RPC, but must preserve the history protocol and the user's indexer.
func (s *Session) configuredNetwork(base Network, cfg walletAPIConfig) Network {
	base.requests = s.requests
	if s.apiUsage == nil {
		s.apiUsage = make(map[string]*apiUsage)
	}
	if s.apiUsage[base.ID] == nil {
		s.apiUsage[base.ID] = &apiUsage{}
	}
	base.usage = s.apiUsage[base.ID]
	base.receipts = &s.receipts
	base.quotaRoute = maphash.String(quotaSeed, s.vault.data.RouteID)
	if cfg.Provider == "" {
		return base
	}
	choices := apiPresets(base)
	for _, p := range choices {
		if p.id != cfg.Provider {
			continue
		}
		if p.id == customProvider {
			p.rpc = cfg.RPC
			cfg.Key = ""
			if base.Tron {
				p.indexer = cfg.IndexerURL
			}
		}
		base.useAPI(p, cfg.Key)
		if cfg.Fallback != "" && slices.Contains(p.fallbacks(choices), cfg.Fallback) {
			for _, other := range choices {
				if other.id == cfg.Fallback {
					base.api.standby = other
				}
			}
		}
		break
	}
	return base
}

func endpointOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" {
		return ""
	}
	return "https://" + u.Host
}

func customEndpoint(raw, saved string, tronRoot bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = saved
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.ContainsAny(raw, "#\\ \t\r\n") || len(raw) > 2048 {
		return "", errors.New("请填写 HTTPS 服务地址，可包含路径，请移除用户名、密码、查询参数和片段")
	}
	// TRON appends its own method path. An EVM endpoint is the exact URL
	// supplied by the provider, including any trailing slash.
	if tronRoot {
		return strings.TrimRight(u.String(), "/"), nil
	}
	return u.String(), nil
}

func (n Network) retryNotice(endpoint string) (int64, string) {
	until, cause := n.endpointCooldown(endpoint)
	switch cause {
	case nil:
		return 0, ""
	case errAPIDailyLimit:
		return until.UnixMilli(), "daily"
	case errAPIRateLimit:
		return until.UnixMilli(), "limit"
	default:
		return until.UnixMilli(), "unavailable"
	}
}

func (n Network) authorizeAPI(r *http.Request) {
	if n.api.key == "" || r.URL.Scheme != "https" {
		return
	}
	switch n.api.provider {
	case gridProvider, publicNodeProvider:
		if r.URL.Host == "api.trongrid.io" {
			r.Header.Set("TRON-PRO-API-KEY", n.api.key)
		}
	case tatumProvider:
		endpoint, _ := url.Parse(n.rpc)
		if r.URL.Host == endpoint.Host || (n.Tron && r.URL.Host == "api.tatum.io") {
			r.Header.Set("x-api-key", n.api.key)
		}
	}
}
func (s *Session) apiSettings() *APISettings {
	for _, base := range s.catalog {
		if base.ID != s.network.ID {
			continue
		}
		ps := apiPresets(base)
		if len(ps) == 0 {
			return nil
		}
		cfg := s.vault.data.APISettings[base.ID]
		v := &APISettings{Selected: ps[0].id, Usage: s.network.usage.snapshot()}
		for _, p := range ps {
			if cfg.Provider == p.id {
				v.Selected = p.id
				v.HasKey = cfg.Key != ""
				v.Fallback = cfg.Fallback
				if p.id == customProvider {
					v.RPC = endpointOrigin(cfg.RPC)
					if base.Tron {
						v.IndexerURL = endpointOrigin(cfg.IndexerURL)
					}
				}
			}
			v.Choices = append(v.Choices, APIChoice{ID: p.id, Name: p.name, URL: p.rpc, Indexer: p.indexName, KeyService: p.keyService, RequireKey: p.requireKey, Fallbacks: p.fallbacks(ps)})
		}
		v.Active = v.Selected
		v.RetryAt, v.RetryReason = s.network.retryNotice(s.network.rpc)
		v.IndexRetryAt, v.IndexRetryReason = s.network.retryNotice(s.network.indexer)
		if v.RetryAt > 0 {
			if _, ok := s.network.readyStandby(); ok {
				v.Active = v.Fallback
			}
		}
		return v
	}
	return nil
}
func (s *Session) setAPI(ctx context.Context, q Command) (View, error) {
	if q.ID != s.vault.account.ID || q.Network != s.network.ID {
		return View{}, errors.New("钱包或网络已切换，请重新打开 API 设置")
	}
	for _, base := range s.catalog {
		if base.ID != q.Network {
			continue
		}
		cfg := s.vault.data.APISettings[q.Network]
		choices := apiPresets(base)
		previousKeyService := ""
		for _, current := range choices {
			if current.id == cfg.Provider {
				previousKeyService = current.keyService
			}
		}
		for _, p := range choices {
			if p.id != q.Provider {
				continue
			}
			key := strings.TrimSpace(q.APIKey)
			if key == "" && previousKeyService == p.keyService && !q.ClearKey {
				key = cfg.Key
			}
			if p.keyService == "" {
				key = ""
			}
			if p.requireKey && key == "" {
				return View{}, errors.New("Tatum 的 TRON 交易记录接口需要个人 API Key")
			}
			if len(key) > 512 || strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
				return View{}, errors.New("API Key 格式无效")
			}
			if q.Fallback != "" && !slices.Contains(p.fallbacks(choices), q.Fallback) {
				return View{}, errors.New("请选择同一网络支持的备用节点")
			}
			next := walletAPIConfig{Provider: p.id, Key: key, Fallback: q.Fallback}
			if p.id == customProvider {
				var err error
				next.RPC, err = customEndpoint(q.RPC, cfg.RPC, base.Tron)
				if err != nil {
					return View{}, err
				}
				if base.Tron {
					index := cfg.IndexerURL
					if index == "" || index == cfg.RPC {
						index = next.RPC
					}
					next.IndexerURL, err = customEndpoint(q.IndexerURL, index, true)
					if err != nil {
						return View{}, err
					}
				}
			}
			configured := s.configuredNetwork(base, next)
			if next != cfg {
				configured.usage = &apiUsage{}
			}
			if err := s.validateAPI(ctx, configured); err != nil {
				return View{}, err
			}
			if err := s.vault.change(func(d *accountState) {
				if d.APISettings == nil {
					d.APISettings = map[string]walletAPIConfig{}
				}
				d.APISettings[base.ID] = next
			}); err != nil {
				return View{}, err
			}
			s.apiUsage[base.ID] = configured.usage
			for index := range s.vault.data.Count {
				delete(s.scanIssues, accountState{Active: index}.cacheKey(q.Network))
			}
			s.useNetwork(q.Network)
			s.updateBatchAPI(s.network)
			return s.view()
		}
	}
	return View{}, errors.New("请选择当前网络支持的 API 节点")
}

func (s *Session) validateAPI(ctx context.Context, n Network) error {
	// Removing an authorization must still work when a provider is down.
	sameIndex := n.indexer == s.network.indexer && n.api.key == s.network.api.key
	samePrimary := sameIndex && n.rpc == s.network.rpc && (s.network.api.provider == "" || n.api.provider == s.network.api.provider)
	if samePrimary && s.network.api.standby.id != "" && n.api.standby.id == "" {
		return nil
	}
	if err := (node{n, s.client}).checkAPI(ctx, sameIndex); err != nil {
		// A verified standby may be enabled while the current RPC is down.
		if !samePrimary || !n.canSwitchRPC(err) {
			return err
		}
	}
	if n.api.standby.id != "" {
		if _, err := (node{n.standbyNetwork(), s.client}).checkRPC(ctx); err != nil {
			return fmt.Errorf("备用节点验证失败，%w", err)
		}
	}
	return nil
}

func (c node) checkRPC(ctx context.Context) (int64, error) {
	if err := c.verify(ctx); err != nil {
		return 0, err
	}
	if !c.Tron {
		var b struct{ Number string }
		if err := c.rpcCall(ctx, "eth_getBlockByNumber", []any{"finalized", false}, &b); err != nil {
			return 0, err
		}
		if _, err := hexutil.DecodeUint64(b.Number); err != nil {
			return 0, errors.New("API 节点无法提供确认区块")
		}
		return 0, nil
	}
	head, err := c.head(ctx, true)
	if err != nil {
		return 0, err
	}
	_, err = c.feeParams(ctx)
	return head.Header.Raw.Timestamp, err
}
func (c node) checkAPI(ctx context.Context, sameIndex bool) error {
	at, err := c.checkRPC(ctx)
	if err != nil || !c.Tron {
		return err
	}
	// A rejected shared TronGrid index must not prevent using a working PublicNode RPC.
	if c.api.provider == publicNodeProvider && c.api.key == "" {
		return nil
	}
	// Validate the index without disclosing the wallet address (public USDT contract, one short interval).
	_, err = c.tronRange(ctx, tronUSDT.Contract, at, at)
	// A verified PublicNode RPC can operate while the already configured
	// TronGrid key recovers. Keep its quota warning on the index alone.
	if err != nil && sameIndex && c.api.provider == publicNodeProvider {
		_, cause := c.endpointCooldown(c.indexer)
		if (cause == errAPIDailyLimit || cause == errAPIRateLimit) && errors.Is(err, cause) {
			return nil
		}
	}
	return err
}
