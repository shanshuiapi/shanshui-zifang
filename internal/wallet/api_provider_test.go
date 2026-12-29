package wallet

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fbsobreira/gotron-sdk/pkg/address"
)

type testAPITransport func(*http.Request) (*http.Response, error)

func (f testAPITransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func apiReply(payload any, status int) *http.Response {
	b, _ := json.Marshal(payload)
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}
}

func apiTronFeeReply() *http.Response {
	var keys []map[string]any
	for _, k := range []string{"getEnergyFee", "getTransactionFee", "getCreateAccountFee", "getCreateNewAccountFeeInSystemContract", "getCreateNewAccountBandwidthRate", "getMaxFeeLimit"} {
		keys = append(keys, map[string]any{"key": k, "value": 1})
	}
	return apiReply(map[string]any{"chainParameter": keys}, 200)
}

func TestWalletAPISelectionAndKeys(t *testing.T) {
	// No public network traffic: the selected destination and credential header are observed before a fixture reply.
	m, _, _ := fixtureClient(t, http.NotFoundHandler())
	dir := t.TempDir()
	s := NewSession(dir, bridge(m))
	defer s.Close()
	populate(t, s)
	v := run(t, s, Command{Action: "network", Network: "tron"}).(View)
	if v.API.Selected != gridProvider || len(v.API.Choices) != 4 || v.API.HasKey {
		t.Fatal("wrong default API")
	}
	credential := rand.Text()
	gridStatus := http.StatusForbidden
	badChain := false
	badFullNode := false
	hits := map[string]int{}
	tr := testAPITransport(func(r *http.Request) (*http.Response, error) {
		host, path := r.URL.Host, r.URL.Path
		hits[host]++
		if strings.Contains(path, s.vault.addresses.TRON) || strings.Contains(r.URL.String(), credential) {
			t.Fatal("validation exposed wallet address or key in URL")
		}
		gridHeader, tatumHeader := r.Header.Get("TRON-PRO-API-KEY"), r.Header.Get("x-api-key")
		if gridHeader != "" && (host != "api.trongrid.io" || gridHeader != credential) || tatumHeader != "" && (host != "api.tatum.io" && host != "tron-mainnet.gateway.tatum.io" || tatumHeader != credential) {
			t.Fatal("key sent to incorrect host")
		}
		switch {
		case strings.HasSuffix(path, "/jsonrpc") || host == "tron-evm-rpc.publicnode.com":
			id := "0x2b6653dc"
			if badChain {
				id = "0x1"
			}
			return apiReply(map[string]string{"result": id}, 200), nil
		case path == "/walletsolidity/getnowblock":
			return apiReply(map[string]any{"blockID": strings.Repeat("a", 64), "block_header": map[string]any{"raw_data": map[string]int64{"number": 50, "timestamp": 1000000}}}, 200), nil
		case path == "/wallet/getchainparameters":
			if badFullNode {
				return apiReply(map[string]string{}, 403), nil
			}
			return apiTronFeeReply(), nil
		case host == "api.tatum.io":
			if tatumHeader != credential {
				return apiReply(nil, 401), nil
			}
			return apiReply(map[string]any{"transactions": []any{}}, 200), nil
		case host == "api.trongrid.io":
			if gridStatus != 200 && gridHeader == "" {
				return apiReply(nil, gridStatus), nil
			}
			return apiReply(map[string]any{"success": true, "data": []any{}}, 200), nil
		default:
			return nil, fmt.Errorf("test unexpectedly requested %s %s", host, path)
		}
	})
	s.client.Transport = tr
	id := s.vault.account.ID
	q := Command{Action: "set-api", ID: id, Network: "tron", Provider: publicNodeProvider}
	s.draft = &draft{}
	s.preview = &Asset{}
	v = run(t, s, q).(View)
	if hits["tron-rpc.publicnode.com"] != 1 || hits["tron-solidity-rpc.publicnode.com"] != 1 || hits["tron-evm-rpc.publicnode.com"] != 1 || hits["api.trongrid.io"] != 0 || s.draft != nil || s.preview != nil || v.API.Selected != publicNodeProvider {
		t.Fatal("independent PublicNode validation or draft invalidation failed", hits)
	}
	// The shared history index still identifies its own 403 without rerouting or changing the chosen endpoint.
	if _, err := (node{s.network, s.client}).tronRange(t.Context(), tronUSDT.Contract, 1, 2); err == nil || !strings.Contains(err.Error(), "api.trongrid.io") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("history refusal not reported: %v", err)
	}
	q.Provider = tatumProvider
	rejects(t, s, q)
	q.APIKey = credential
	badChain = true
	rejects(t, s, q)
	badChain = false
	badFullNode = true
	rejects(t, s, q)
	badFullNode = false
	if s.network.api.provider != publicNodeProvider {
		t.Fatal("failed validation replaced a working configuration")
	}
	v = run(t, s, q).(View)
	if v.API.Selected != tatumProvider || !v.API.HasKey || hits["api.tatum.io"] != 2 {
		t.Fatal("Tatum index was not checked with the credential")
	}
	wire, _ := json.Marshal(v)
	if bytes.Contains(wire, []byte(credential)) {
		t.Fatal("wallet view exposed key")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, path := range files {
		b, _ := os.ReadFile(path)
		if bytes.Contains(b, []byte(credential)) {
			t.Fatal("unprotected API key on disk")
		}
	}
	s.Close()
	v = run(t, s, Command{Action: "unlock", ID: id, Password: testPassword}).(View)
	waitRoute(t, s.link)
	s.client.Transport = tr
	if v.API.Selected != tatumProvider || !v.API.HasKey || s.network.api.key != credential {
		t.Fatal("provider or credential not restored")
	}
	run(t, s, Command{Action: "add-account"})
	q.APIKey = ""
	run(t, s, q) // retained across child accounts
	q.Provider = gridProvider
	rejects(t, s, q) // switching providers never reuses a Tatum credential for TronGrid
	q.APIKey = credential
	run(t, s, q)
	q.Provider = publicNodeProvider
	q.APIKey = ""
	v = run(t, s, q).(View)
	if !v.API.HasKey {
		t.Fatal("same index credential was discarded")
	}
	q.ClearKey = true
	v = run(t, s, q).(View)
	if v.API.HasKey || s.network.api.key != "" {
		t.Fatal("key was not removed")
	}
	wrong := q
	wrong.ID = "other-wallet"
	rejects(t, s, wrong)
	wrong = q
	wrong.Network = "nile"
	rejects(t, s, wrong)
	wrong = q
	wrong.Provider = "https://arbitrary.invalid"
	rejects(t, s, wrong)
	v = run(t, s, Command{Action: "network", Network: "ethereum"}).(View)
	if v.API.Selected != "default" || s.network.api.key != "" {
		t.Fatal("config leaked between networks")
	}
}

func TestAPIKeyOrigin(t *testing.T) {
	n := networks[2]
	n.useAPI(apiPresets(n)[2], rand.Text())
	for _, u := range []string{"http://api.tatum.io/v3/tron", "https://api.tatum.io.evil.invalid/", "https://api.tatum.io:444/", "https://api.trongrid.io/", "https://coins.llama.fi/"} {
		r, _ := http.NewRequest(http.MethodGet, u, nil)
		n.authorizeAPI(r)
		if len(r.Header) != 0 {
			t.Fatal("credential leaked across origins", u)
		}
	}
}

func TestWalletAPIRetainedTronGridQuota(t *testing.T) {
	s, q := quickFixture(t, "tron")
	s.link = quickReady{}
	q.Action, q.Provider = "set-api", publicNodeProvider
	key := rand.Text()
	for _, tc := range []struct {
		name    string
		blocked error
		status  int
		reason  string
	}{
		{"daily", errAPIDailyLimit, 0, "daily"},
		{"rate", errAPIRateLimit, 0, "limit"},
		{"new-limit", nil, 429, "limit"},
		{"new-key", errAPIDailyLimit, 429, ""},
		{"rejected-key", nil, 403, ""},
		{"incompatible-index", nil, 200, ""},
		{"changed-index", errAPIDailyLimit, 0, ""},
		{"blocked-rpc", errAPIRateLimit, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.requests = &apiScheduler{}
			s.vault.data.APISettings = map[string]walletAPIConfig{"tron": {Provider: gridProvider, Key: key}}
			s.useNetwork("tron")
			if tc.blocked != nil {
				req, err := http.NewRequest(http.MethodGet, s.network.indexer, nil)
				if err != nil {
					t.Fatal(err)
				}
				s.network.authorizeAPI(req)
				(node{Network: s.network}).cooldown(req, time.Minute, tc.blocked)
			}
			if tc.name == "changed-index" {
				s.network.indexer = "https://old-index.invalid"
			}
			command := q
			if tc.name == "new-key" {
				command.APIKey = rand.Text()
			}
			var rpcReads, indexReads int
			s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "api.trongrid.io" {
					indexReads++
					if tc.status == 0 || req.Header.Get("TRON-PRO-API-KEY") == "" {
						t.Fatal("unexpected index request")
					}
					return apiReply(map[string]string{"error": "unavailable"}, tc.status), nil
				}
				if req.Header.Get("TRON-PRO-API-KEY") != "" {
					t.Fatal("credential sent to PublicNode")
				}
				rpcReads++
				switch req.URL.Host {
				case "tron-evm-rpc.publicnode.com":
					return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
				case "tron-solidity-rpc.publicnode.com":
					return apiReply(map[string]any{"blockID": strings.Repeat("a", 64), "block_header": map[string]any{"raw_data": map[string]int64{"number": 42, "timestamp": nowMS()}}}, 200), nil
				case "tron-rpc.publicnode.com":
					if tc.name == "blocked-rpc" {
						return apiReply(nil, 429), nil
					}
					return apiTronFeeReply(), nil
				default:
					t.Fatal("unexpected host", req.URL.Host)
					return nil, nil
				}
			})}
			value, err := s.Execute(t.Context(), command)
			if rpcReads != 3 || (tc.status != 0) != (indexReads == 1) {
				t.Fatalf("RPC reads=%d index reads=%d", rpcReads, indexReads)
			}
			if tc.reason == "" {
				if err == nil || s.network.api.provider != gridProvider || s.network.api.key != key {
					t.Fatal("invalid change replaced working settings")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			api := value.(View).API
			if api.Active != publicNodeProvider || !api.HasKey || s.network.api.key != key || api.RetryAt != 0 || api.IndexRetryAt <= nowMS() || api.IndexRetryReason != tc.reason {
				t.Fatal("lost retained key or independent cooldown", api)
			}
		})
	}
}

func TestWalletAPIStandbySettings(t *testing.T) {
	s, q := quickFixture(t, "bsc")
	s.link = quickReady{}
	q.Action, q.Provider, q.Fallback = "set-api", "default", "bnbchain"
	badChain, offline := true, false
	var calls int
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if offline && r.URL.Host == "bsc-rpc.publicnode.com" {
			return apiReply(nil, 503), nil
		}
		var body struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		switch body.Method {
		case "eth_chainId":
			id := "0x38"
			if badChain && r.URL.Host == "bsc-dataseed.bnbchain.org" {
				id = "0x1"
			}
			return apiReply(map[string]string{"result": id}, 200), nil
		case "eth_getBlockByNumber":
			return apiReply(map[string]any{"result": map[string]string{"number": "0x24"}}, 200), nil
		default:
			t.Fatalf("unexpected API validation %s", body.Method)
			return nil, nil
		}
	})}
	if s.apiSettings().Fallback != "" {
		t.Fatal("backup enabled by default")
	}
	rejects(t, s, q)
	if s.apiSettings().Fallback != "" {
		t.Fatal("wrong-chain backup set")
	}
	badChain, offline = false, true
	v := run(t, s, q).(View)
	if v.API.Active != "bnbchain" || v.API.RetryAt <= nowMS() || v.API.RetryReason != "unavailable" || v.API.IndexRetryAt != 0 {
		t.Fatal("could not enable backup during outage", v.API)
	}
	s.Close()
	v = run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword}).(View)
	if v.API.Fallback != "bnbchain" || s.network.preferredRPC().api.provider != "bnbchain" {
		t.Fatal("backup authorization lost on reopen")
	}
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) { calls++; return apiReply(nil, 503), nil })}
	before := calls
	q.Fallback = ""
	v = run(t, s, q).(View)
	if v.API.Active != "default" || v.API.Fallback != "" || calls != before {
		t.Fatal("could not revoke backup while primary is offline")
	}
}

func TestWalletAPICustomTronOrigin(t *testing.T) {
	s, q := quickFixture(t, "tron")
	s.link = quickReady{}
	secret := rand.Text()
	q.Action, q.Provider = "set-api", customProvider
	q.APIKey = secret
	var indexHost string
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("TRON-PRO-API-KEY") != "" || r.Header.Get("x-api-key") != "" || strings.Contains(r.URL.Path, s.vault.addresses.TRON) {
			t.Fatal("custom endpoint received credential header or wallet address during validation")
		}
		if !strings.HasPrefix(r.URL.Path, "/"+secret+"/") {
			t.Fatal("lost custom service path")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/jsonrpc"):
			return apiReply(map[string]string{"result": "0x2b6653dc"}, 200), nil
		case strings.HasSuffix(r.URL.Path, "/walletsolidity/getnowblock"):
			return apiReply(map[string]any{"blockID": strings.Repeat("a", 64), "block_header": map[string]any{"raw_data": map[string]int64{"number": 42, "timestamp": nowMS()}}}, 200), nil
		case strings.HasSuffix(r.URL.Path, "/wallet/getchainparameters"):
			return apiTronFeeReply(), nil
		case strings.Contains(r.URL.Path, "/v1/accounts/"):
			indexHost = r.URL.Host
			return apiReply(map[string]any{"success": true, "data": []any{}}, 200), nil
		default:
			t.Fatal("unexpected endpoint")
			return nil, nil
		}
	})}
	for _, invalid := range []string{"http://test.invalid", "https://user@host.invalid", "https://host.invalid?q=" + secret, "https://host.invalid/#fragment", "https://host.invalid/bad path"} {
		q.RPC = invalid
		if _, err := s.Execute(t.Context(), q); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatal("invalid endpoint accepted or echoed")
		}
	}
	for _, step := range []struct{ rpc, indexer, want string }{
		{"one.invalid", "", "one.invalid"}, {"two.invalid", "", "two.invalid"},
		{"three.invalid", "index.invalid", "index.invalid"}, {"four.invalid", "", "index.invalid"},
	} {
		q.RPC = "https://" + step.rpc + "/" + secret + "/"
		q.IndexerURL = ""
		if step.indexer != "" {
			q.IndexerURL = "https://" + step.indexer + "/" + secret
		}
		indexHost = ""
		v := run(t, s, q).(View)
		wire, err := json.Marshal(v)
		if err != nil || bytes.Contains(wire, []byte(secret)) || v.API.HasKey || v.API.RPC != "https://"+step.rpc || v.API.IndexerURL != "https://"+step.want || indexHost != step.want {
			t.Fatal("wrong origin or exposed service path")
		}
	}
	s.Close()
	run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
	if s.network.rpc != strings.TrimSuffix(q.RPC, "/") || s.network.indexer != "https://index.invalid/"+secret {
		t.Fatal("lost custom endpoints on reopen")
	}
}

func TestWalletAPICustomEVMOrigin(t *testing.T) {
	for _, network := range []string{"bsc", "polygon"} {
		t.Run(network, func(t *testing.T) {
			s, q := quickFixture(t, network)
			s.link = quickReady{}
			base := s.network
			api := s.apiSettings()
			if len(api.Choices) != 3 || api.Choices[2].ID != customProvider || api.Choices[2].Indexer != "SQD" || len(api.Choices[2].Fallbacks) > 0 {
				t.Fatal("custom RPC must follow the two built-in providers and retain the chain's index")
			}
			const origin = "https://rpc.invalid:8443"
			secret := rand.Text()
			endpoint := origin + "/v2/" + secret + "/"
			q.Action, q.Provider, q.APIKey = "set-api", customProvider, rand.Text()
			chainID, finalized := "0x1", ""
			archive, ok := (node{Network: base}).publicArchive()
			if !ok {
				t.Fatal("missing archive")
			}
			var checks, heads, indexReads, archiveReads int
			s.client = &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("x-api-key") != "" || req.Header.Get("TRON-PRO-API-KEY") != "" {
					t.Fatal("credential header crossed services")
				}
				switch req.URL.String() {
				case base.indexer + "/finalized-head":
					indexReads++
					return apiReply(map[string]int{"number": 45}, 200), nil
				case archive.rpc:
					archiveReads++
					return apiReply(map[string]string{"result": chainID}, 200), nil
				case endpoint:
				default:
					t.Fatal("unexpected service or altered RPC path")
				}
				var call struct {
					Method string
					Params []any
				}
				if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
					t.Fatal(err)
				}
				switch call.Method {
				case "eth_chainId":
					checks++
					return apiReply(map[string]string{"result": chainID}, 200), nil
				case "eth_getBlockByNumber":
					if len(call.Params) != 2 || call.Params[0] != "finalized" || call.Params[1] != false {
						t.Fatal("expected finalized head")
					}
					heads++
					return apiReply(map[string]any{"result": map[string]string{"number": finalized}}, 200), nil
				}
				t.Fatal("unexpected verification call")
				return nil, nil
			})}
			for _, invalid := range []string{"", "http://rpc.invalid", "https://name@rpc.invalid", endpoint + "?token=x", endpoint + "#fragment"} {
				q.RPC = invalid
				if _, err := s.Execute(t.Context(), q); err == nil || strings.Contains(err.Error(), secret) {
					t.Fatal("invalid endpoint accepted or echoed")
				}
			}
			q.RPC, q.Fallback = endpoint, "default"
			rejects(t, s, q)
			q.Fallback = ""
			rejects(t, s, q) // Wrong chain.
			chainID = fmt.Sprintf("0x%x", base.ChainID)
			rejects(t, s, q) // Missing finalized block.
			if s.network.rpc != base.rpc || checks != 2 || heads != 1 {
				t.Fatal("failed validation changed the RPC or exposed data to a rejected endpoint")
			}
			finalized = "0x2d"
			for _, rpc := range []string{endpoint, ""} {
				q.RPC = rpc
				v := run(t, s, q).(View)
				wire, err := json.Marshal(v)
				if err != nil || bytes.Contains(wire, []byte(secret)) || v.API.RPC != origin || v.API.Selected != customProvider || v.API.IndexerURL != "" || v.API.HasKey || v.API.Fallback != "" {
					t.Fatal("custom RPC settings exposed a path or inherited permissions")
				}
			}
			c := node{s.network, s.client}
			if _, err := c.sqdHead(t.Context()); err != nil {
				t.Fatal(err)
			}
			historical, ok := c.publicArchive()
			if !ok || historical.verify(t.Context()) != nil || indexReads != 1 || archiveReads != 1 || checks != 4 || heads != 3 {
				t.Fatal("history reads did not use their own endpoints")
			}
			s.Close()
			run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword})
			if s.network.rpc != endpoint || s.network.indexer != base.indexer || s.network.api.key != "" || s.network.api.standby.id != "" {
				t.Fatal("custom RPC or index changed on reopen")
			}
		})
	}
}

func TestTatumTronConfirmedHistory(t *testing.T) {
	ownerRaw := append([]byte{0x41}, bytes.Repeat([]byte{0x11}, 20)...)
	payeeRaw := append([]byte{0x41}, bytes.Repeat([]byte{0x22}, 20)...)
	owner, other := address.Address(ownerRaw).String(), address.Address(payeeRaw).String()
	contract, _ := address.Base58ToAddress(tronUSDT.Contract)
	n := networks[2]
	n.useAPI(apiPresets(n)[2], rand.Text())
	nativeHash, tokenHash := strings.Repeat("1", 64), strings.Repeat("2", 64)
	pages := 0
	badPage := false
	badReceipt := false
	c := node{n, &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("x-api-key") != n.api.key {
			t.Fatal("missing scoped key")
		}
		q := r.URL.Query()
		switch {
		case r.URL.Host == "api.tatum.io":
			pages++
			if q.Get("minTimestamp") != "1000" || q.Get("maxTimestamp") != "2000" || q.Get("onlyConfirmed") != "true" || q.Get("orderBy") != "block_timestamp,asc" {
				t.Fatal("invalid history range")
			}
			if badPage {
				return apiReply(map[string]string{"next": "opaque"}, 200), nil
			}
			if strings.HasSuffix(r.URL.Path, "/trc20") {
				if q.Get("contractAddress") != tronUSDT.Contract || q.Has("next") || q.Has("tokenAddress") {
					t.Fatal("bad token page")
				}
				return apiReply(map[string]any{"transactions": []any{map[string]any{"txID": tokenHash, "tokenInfo": map[string]string{"address": tronUSDT.Contract}, "value": "999999"}}}, 200), nil
			}
			if q.Has("next") {
				if q.Get("next") != "cursor/2" {
					t.Fatal("lost page cursor")
				}
				return apiReply(map[string]any{"transactions": []any{}}, 200), nil
			}
			return apiReply(map[string]any{"next": "cursor/2", "transactions": []any{map[string]any{"txID": nativeHash, "ret": []any{map[string]string{"contractRet": "SUCCESS"}}, "blockNumber": 33, "rawData": map[string]any{"timestamp": 1, "contract": []any{map[string]any{"type": "TransferContract", "parameter": map[string]any{"value": map[string]any{"owner_address": hex.EncodeToString(ownerRaw), "toAddressBase58": other, "amount": 1000000}}}}}}}}, 200), nil
		case r.URL.Path == "/walletsolidity/getblockbynum":
			return apiReply(map[string]any{"block_header": map[string]any{"raw_data": map[string]int64{"number": 33, "timestamp": 1234}}}, 200), nil
		case r.URL.Path == "/walletsolidity/gettransactioninfobyid":
			id := tokenHash
			if badReceipt {
				id = nativeHash
			}
			return apiReply(map[string]any{"id": id, "blockTimeStamp": 1500, "receipt": map[string]string{"result": "SUCCESS"}, "log": []any{map[string]any{"address": hex.EncodeToString(contract[1:]), "topics": []string{transferTopic, fmt.Sprintf("%064x", payeeRaw[1:]), fmt.Sprintf("%064x", ownerRaw[1:])}, "data": fmt.Sprintf("%064x", 2000000)}}}, 200), nil
		default:
			return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Host)
		}
	})}}
	rows, err := c.tronRange(t.Context(), owner, 1000, 2000)
	if err != nil || pages != 3 || len(rows) != 2 || rows[0].Amount != "1" || rows[0].At != 1234 || rows[0].To != other || rows[1].To != owner || rows[1].Amount != "2" || rows[1].Asset != tronUSDT.key() || rows[1].Height != 1500 {
		t.Fatalf("wrong indexed events %+v, pages=%d, err=%v", rows, pages, err)
	}
	badReceipt = true
	if _, err = c.tronRange(t.Context(), owner, 1000, 2000); err == nil {
		t.Fatal("wrong receipt trusted")
	}
	badReceipt = false
	badPage = true
	if _, err = c.tronRange(t.Context(), owner, 1000, 2000); err == nil {
		t.Fatal("malformed page treated as empty history")
	}
}
