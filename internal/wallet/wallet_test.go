package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"github.com/shanshuiapi/shanshui-zifang/internal/portablevault"
	"google.golang.org/protobuf/proto"
)

const testPIN = "479201"
const testPassword = "wallet-test-only-2026"

func run(t *testing.T, s *Session, q Command) any {
	t.Helper()
	v, err := s.Execute(t.Context(), q)
	if err != nil {
		t.Fatal(q.Action, err)
	}
	return v
}
func rejects(t *testing.T, s *Session, q Command) {
	t.Helper()
	if _, err := s.Execute(t.Context(), q); err == nil {
		t.Fatalf("unexpected success for %s", q.Action)
	}
}

func rejectPINBeforeRPC(t *testing.T, s *Session, q Command) {
	t.Helper()
	upstream := s.client.Transport
	defer func() { s.client.Transport = upstream }()
	s.client.Transport = testAPITransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("incorrect payment PIN reached the RPC transport")
		return nil, nil
	})
	before := s.vault.data.PIN.Failures
	if _, err := s.Execute(t.Context(), q); err == nil || !strings.Contains(err.Error(), "支付 PIN 不正确") || s.vault.data.PIN.Failures != before+1 {
		t.Fatal("incorrect PIN must count as one local failure", err)
	}
}

// The KDF and batch fixtures sign a locally constructed draft without a live quote.
func (s *Session) sign(d *draft, c node, pin string) ([]byte, string, error) {
	key, err := s.paymentKey(c.Tron, pin)
	if err != nil {
		return nil, "", err
	}
	defer wipeKey(key)
	return signWithKey(d, c, key)
}

func populate(t *testing.T, s *Session) {
	t.Helper()
	run(t, s, Command{Action: "import", Name: "测试账户", Words: publicWords, Password: testPassword})
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	run(t, s, Command{Action: "bind", RouteID: "test-route"})
	waitRoute(t, s.link)
}
func TestRestoreVectorsAndIndependentWallet(t *testing.T) {
	dir := t.TempDir()
	s := NewSession(dir, nil)
	defer s.Close()
	q := Command{Action: "import", Name: "测试", Words: publicWords, Password: testPassword}
	v := run(t, s, q).(View)
	if v.Addresses.EVM != "0x9858EfFD232B4033E47d90003D41EC34EcaEda94" {
		t.Fatalf("EVM = %s", v.Addresses.EVM)
	}
	priv, _ := crypto.HexToECDSA("b5a4cea271ff424d7c31dc12a3e43e401df7a40d7412a15750f3f0b6b5449a28")
	if v.Addresses.TRON != address.PubkeyToAddress(priv.PublicKey).String() {
		t.Fatal("TRON reference mismatch")
	}
	if _, err := s.Execute(t.Context(), Command{Action: "sync", Network: "ethereum"}); err == nil {
		t.Fatal("offline wallet synced")
	}
	raw, err := os.ReadFile(filepath.Join(dir, v.Open.ID+".wallet"))
	if err != nil || bytes.Contains(raw, []byte("abandon")) || bytes.Contains(raw, []byte(testPassword)) {
		t.Fatal("secrets on disk")
	}
	for _, blob := range [][]byte{s.vault.file.Keys, s.vault.file.State} {
		m, err := portablevault.MetadataOf(blob)
		if err != nil || m.RecoveryAvailable {
			t.Fatal("unexpected recovery key")
		}
	}
	run(t, s, Command{Action: "lock"})
	rejects(t, s, Command{Action: "unlock", ID: v.Open.ID, Password: "wrong password"})
	q.Password = "replacement wallet password"
	v2 := run(t, s, q).(View)
	if v2.Addresses != v.Addresses || v2.Open.ID != v.Open.ID {
		t.Fatal("failed to restore identity")
	}
	run(t, s, Command{Action: "lock"})
	rejects(t, s, Command{Action: "unlock", ID: v.Open.ID, Password: testPassword})
	run(t, s, Command{Action: "unlock", ID: v.Open.ID, Password: q.Password})
	if run(t, s, Command{Action: "view"}).(View).Open.ID != v.Open.ID {
		t.Fatal("read should preserve unlock")
	}
	q.Extension = "different"
	run(t, s, Command{Action: "lock"})
	if run(t, s, q).(View).Open.ID == v.Open.ID {
		t.Fatal("passphrase ignored")
	}
	for _, v := range []string{"1e6", ".7", "1.0000001", "-1", "0"} {
		if _, err := parseAmount(v, 6); err == nil {
			t.Fatal(v)
		}
	}
}

func TestPaymentScopeCheckedBeforePINAndRPC(t *testing.T) {
	s, scope := quickFixture(t, "bsc")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("a mismatched payment scope reached the RPC transport")
		return nil, nil
	})}
	d := &draft{Quote: Quote{Intent: Intent{Network: scope.Network}, ID: "reviewed", Expires: nowMS() + 60_000}}
	s.draft, s.draftEpoch = d, paymentEpoch.Load()
	for _, requestScope := range []Command{
		{ID: "other-wallet", Number: scope.Number}, {ID: scope.ID, Number: 2},
		{ID: scope.ID}, {Number: scope.Number},
	} {
		for _, action := range []string{"quote", "send"} {
			q := Command{Action: action, ID: requestScope.ID, Number: requestScope.Number, Network: scope.Network,
				Asset: bscUSDT.key(), To: "0x0000000000000000000000000000000000000011", Amount: "1", QuoteID: d.ID, PIN: "000000"}
			if _, err := s.Execute(t.Context(), q); err == nil || !strings.Contains(err.Error(), "钱包或账户已切换") {
				t.Fatalf("%s accepted stale or incomplete identity: %v", action, err)
			}
		}
	}
	if s.draft != d || s.vault.data.PIN.Failures != 0 {
		t.Fatal("a mismatched request replaced the current quote or consumed a PIN attempt")
	}
}

func TestCheckPaymentPINIsLocalAndDoesNotAuthorize(t *testing.T) {
	s, q := quickFixture(t, "bsc")
	v := run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN}).(View)
	q.Action, q.PaymentRevision, q.PIN = "check-payment-pin", v.PaymentRevision, "000000"
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("a local PIN check or unauthenticated send reached the RPC transport")
		return nil, nil
	})}
	d := &draft{Quote: Quote{Intent: Intent{Network: q.Network}, ID: "existing", Expires: nowMS() + 60_000}}
	s.draft, s.draftEpoch = d, paymentEpoch.Load()
	for _, bad := range []Command{
		{ID: q.ID, Number: 1, Network: q.Network},
		{ID: "another", Number: 1, Network: q.Network, PaymentRevision: q.PaymentRevision},
		{ID: q.ID, Number: 2, Network: q.Network, PaymentRevision: q.PaymentRevision},
		{ID: q.ID, Number: 1, Network: "tron", PaymentRevision: q.PaymentRevision},
	} {
		bad.Action, bad.PIN = q.Action, q.PIN
		rejects(t, s, bad)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Execute(ctx, q); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled check did not stop before PIN verification", err)
	}
	s.runs = map[string]*batchRun{"busy": {account: 0, node: node{Network: s.network}}}
	_, err := s.Execute(t.Context(), q)
	delete(s.runs, "busy")
	if err == nil || !strings.Contains(err.Error(), "转账任务") || s.vault.data.PIN.Failures != 0 {
		t.Fatal("invalid, canceled or busy requests consumed a PIN attempt", err)
	}
	rejectPINBeforeRPC(t, s, q)
	q.PIN = testPIN
	if got := run(t, s, q); got != true || s.vault.data.PIN.Failures != 0 {
		t.Fatal("successful check must return only true and reset the shared failure counter")
	}
	if s.draft != d || s.paymentRevision() != q.PaymentRevision || s.quick != nil || s.paired != nil || len(s.vault.data.Payments) != 0 {
		t.Fatal("local PIN check changed the current quote, grant or journal")
	}
	send := q
	send.Action, send.QuoteID, send.PIN = "send", d.ID, ""
	rejects(t, s, send)
	send.PIN = "000000"
	rejectPINBeforeRPC(t, s, send)
	q.PIN = "000000"
	for i := 1; i < pinLimit; i++ {
		rejects(t, s, q)
	}
	if s.vault.data.PIN.Failures != pinLimit || s.draft != nil || s.paymentRevision() == q.PaymentRevision {
		t.Fatal("PIN lockout did not revoke the active payment scope")
	}
}

func TestPaymentRevisionRejectsDelayedInput(t *testing.T) {
	s, scope := quickFixture(t, "tron")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("stale payment input reached the RPC transport")
		return nil, nil
	})}
	preset := scope
	preset.Action, preset.To, preset.Amount = "set-rental", tierTestAddress(3), "1"
	initial := run(t, s, preset).(View)
	if initial.PaymentRevision == "" || initial.PaymentRevision != run(t, s, Command{Action: "summary-view"}).(View).PaymentRevision {
		t.Fatal("view polling must preserve a nonempty payment revision")
	}
	check := func(change string, update func()) {
		t.Helper()
		stale := run(t, s, Command{Action: "view"}).(View).PaymentRevision
		update()
		d := &draft{Quote: Quote{Intent: Intent{Network: scope.Network}, ID: "fresh", Expires: nowMS() + 60_000}}
		s.draft, s.draftEpoch = d, paymentEpoch.Load()
		for _, action := range []string{"check-payment-pin", "quote", "quote-rental", "send"} {
			q := scope
			q.Action, q.PaymentRevision = action, stale
			q.Asset, q.To, q.Amount = tronUSDT.key(), tierTestAddress(2), "1"
			q.PIN = "000000"
			if action == "send" {
				q.QuoteID = d.ID
			}
			if _, err := s.Execute(t.Context(), q); err == nil || !strings.Contains(err.Error(), "支付状态已变化") {
				t.Fatalf("%s accepted delayed %s after %s: %v", scope.Network, action, change, err)
			}
		}
		if s.draft != d || s.vault.data.PIN.Failures != 0 || len(s.vault.data.Payments) != 0 {
			t.Fatalf("stale input affected the new payment after %s", change)
		}
	}
	check("lock before estimate", InvalidatePaymentGrants)
	check("account round trip", func() {
		run(t, s, Command{Action: "add-account"})
		run(t, s, Command{Action: "select-account", Number: 1})
	})
	check("automatic rental change", func() {
		preset.Auto = true
		run(t, s, preset)
	})
	check("quick authorization change", func() {
		profile := s.quickProfile()
		profile.Limits.TrustedOnly = false
		scope.Action, scope.PIN, scope.Quick = "quick-enable", testPIN, &QuickSettings{scope.Network: profile}
		run(t, s, scope)
	})
}

func TestEVMRouteAndAmbiguousBroadcast(t *testing.T) {
	var broadcasts [][]byte
	confirmed := false
	badChain := false
	nonce := "0x1"
	hash := ""
	chainID := "0x1"
	oracleCalls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			emit(w, map[string]any{"items": []any{}})
			return
		}
		var call struct {
			Method string
			Params []json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&call)
		var data any
		switch call.Method {
		case "eth_chainId":
			data = chainID
			if badChain {
				data = "0xdead"
			}
		case "eth_getBalance":
			data = "0x3635c9adc5dea00000"
		case "eth_maxPriorityFeePerGas":
			data = "0x10"
		case "eth_estimateGas":
			data = "0xc350"
		case "eth_getTransactionCount":
			data = nonce
			if string(call.Params[1]) == `"finalized"` {
				data = "0x0"
			}
		case "eth_getBlockByNumber":
			data = map[string]string{"baseFeePerGas": "0x20", "number": "0x20"}
		case "eth_call":
			var opts struct{ To string }
			json.Unmarshal(call.Params[0], &opts)
			if strings.HasSuffix(opts.To, "000F") {
				oracleCalls++
			}
			data = fmt.Sprintf("0x%064x", 1000000000)
		case "eth_sendRawTransaction":
			var raw string
			json.Unmarshal(call.Params[0], &raw)
			wire, _ := hexutil.Decode(raw)
			broadcasts = append(broadcasts, wire)
			var tx types.Transaction
			tx.UnmarshalBinary(wire)
			hash = tx.Hash().Hex()
			if len(broadcasts) == 1 {
				http.Error(w, "unavailable", 503)
				return
			}
			data = hash
		case "eth_getTransactionReceipt":
			if confirmed {
				data = map[string]any{"transactionHash": hash, "status": "0x1", "blockNumber": "0x10", "logs": []chainLog{{Address: networks[0].Assets[1].Contract, Topics: []string{transferTopic, fmt.Sprintf("%064x", common.HexToAddress("0x9858EfFD232B4033E47d90003D41EC34EcaEda94").Bytes()), fmt.Sprintf("%064x", 17)}, Data: fmt.Sprintf("%064x", 1250000)}}}
			}
		default:
			t.Errorf("unexpected RPC %s", call.Method)
			return
		}
		emit(w, map[string]any{"id": 1, "jsonrpc": "2.0", "result": data})
	})
	m, stop, n := fixtureClient(t, handler)
	dir := t.TempDir()
	s := NewSession(dir, bridge(m))
	defer s.Close()
	bn := networks[1]
	bn.rpc = n.rpc
	s.catalog = []Network{n, bn}
	populate(t, s)
	to := "0x0000000000000000000000000000000000000011"
	ask := Command{Action: "quote", ID: s.vault.account.ID, Number: 1, Network: n.ID, Asset: networks[0].Assets[1].key(), To: to, Amount: "1.25"}
	q := run(t, s, ask).(Quote)
	rejectPINBeforeRPC(t, s, Command{Action: "send", Network: n.ID, QuoteID: q.ID, PIN: "000000"})
	badChain = true
	rejects(t, s, Command{Action: "send", Network: n.ID, QuoteID: q.ID, PIN: testPIN})
	badChain = false
	nonce = "0x2"
	rejects(t, s, Command{Action: "send", Network: n.ID, QuoteID: q.ID, PIN: testPIN})
	nonce = "0x1"
	run(t, s, Command{Action: "network", Network: "base"})
	rejects(t, s, Command{Action: "send", Network: "base", QuoteID: q.ID, PIN: testPIN})
	chainID = "0x2105"
	run(t, s, Command{Action: "quote", Network: "base", Asset: "native", To: to, Amount: "0.0001"})
	if oracleCalls != 2 {
		t.Fatal("Base quote omitted fee oracle")
	}
	run(t, s, Command{Action: "network", Network: n.ID})
	chainID = "0x1"
	if len(s.vault.data.Payments) != 0 || len(broadcasts) != 0 {
		t.Fatal("a pre-signing rejection created a payment")
	}
	checkResult := func(v View, state string) {
		t.Helper()
		if v.Transfer == nil || v.Transfer.State != state || v.Transfer.Hash != hash || v.Transfer.Asset != ask.Asset || v.Network != n.ID || v.Number != 1 || v.Open.ID != s.vault.account.ID {
			t.Fatalf("wrong signed payment result: %+v", v.Transfer)
		}
	}
	q = run(t, s, ask).(Quote)
	checkResult(run(t, s, Command{Action: "send", ID: ask.ID, Number: ask.Number, Network: n.ID, QuoteID: q.ID, PIN: testPIN}).(View), "unknown")
	if len(broadcasts) != 1 || hash != s.vault.data.Payments[0].Hash {
		t.Fatal("signed journal missing")
	}
	id := s.vault.account.ID
	s.Close()
	s = NewSession(dir, bridge(m))
	defer s.Close()
	s.catalog = []Network{n}
	run(t, s, Command{Action: "unlock", ID: id, Password: testPassword})
	waitRoute(t, s.link)
	rejects(t, s, ask)
	rejects(t, s, Command{Action: "retry", Network: n.ID, Hash: hash, PIN: "000000"})
	if len(broadcasts) != 1 {
		t.Fatal("rebroadcast without PIN approval")
	}
	checkResult(run(t, s, Command{Action: "retry", Network: n.ID, Hash: hash, PIN: testPIN}).(View), "pending")
	if len(broadcasts) != 2 || !bytes.Equal(broadcasts[0], broadcasts[1]) {
		t.Fatal("different transaction on retry")
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(broadcasts[0]); err != nil {
		t.Fatal(err)
	}
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(1)), &tx)
	if err != nil || sender.Hex() != q.From || tx.To().Hex() != common.HexToAddress(n.Assets[1].Contract).Hex() || !bytes.Equal(tx.Data(), abiCall("a9059cbb", common.HexToAddress(to).Bytes(), big.NewInt(1250000).Bytes())) {
		t.Fatal("signed ERC20 intent mismatch")
	}
	confirmed = true
	checkResult(run(t, s, Command{Action: "retry", Network: n.ID, Hash: hash}).(View), "confirmed")
	if len(broadcasts) != 2 {
		t.Fatal("replayed a transaction with a confirmed receipt")
	}
	run(t, s, Command{Action: "sync", Network: n.ID})
	if s.vault.data.Payments[0].State != "confirmed" || len(s.vault.data.Payments[0].Raw) > 0 {
		t.Fatal("final receipt not reconciled")
	}
	checkResult(run(t, s, Command{Action: "retry", Network: n.ID, Hash: hash}).(View), "confirmed")
	if len(broadcasts) != 2 {
		t.Fatal("replayed an already reconciled payment")
	}
	stop()
	rejects(t, s, ask)
}
func TestTRONTransfersAndReceipt(t *testing.T) {
	var hash string
	var wire []byte
	transactions := map[string][]byte{}
	var alterTransfer func(map[string]any)
	var missingBaseline bool
	funded := true
	var badAccount bool
	rental := rentalFixture{balance: 500000000, energyLimit: 40000}
	ledger := &tronTestLedger{rental: &rental, energyUsed: 65_000}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		var out any
		switch r.URL.Path {
		case "/jsonrpc":
			out = map[string]any{"result": "0x2b6653dc"}
		case "/wallet/getaccount":
			if badAccount {
				out = map[string]string{"Error": "unavailable"}
			} else if missingBaseline {
				missingBaseline = false
				out = struct{}{}
			} else if funded {
				out = map[string]any{"address": in["address"], "balance": rental.balance, "account_resource": map[string]int64{"acquired_delegated_frozenV2_balance_for_energy": rental.delegated}}
			} else {
				out = struct{}{}
			}
		case "/wallet/getnowblock", "/walletsolidity/getnowblock":
			out = map[string]any{"blockID": fmt.Sprintf("%016x%048x", 150, 42), "block_header": map[string]any{"raw_data": map[string]any{"number": 150, "timestamp": nowMS()}}}
		case "/wallet/getchainparameters":
			params := []map[string]any{}
			for k, v := range map[string]int{"getEnergyFee": 100, "getTransactionFee": 1000, "getCreateAccountFee": 100000, "getCreateNewAccountFeeInSystemContract": 1000000, "getCreateNewAccountBandwidthRate": 1, "getMaxFeeLimit": 1000000000} {
				params = append(params, map[string]any{"key": k, "value": v})
			}
			out = map[string]any{"chainParameter": params}
		case "/wallet/getaccountresource":
			ledger.resourceReads++
			out = map[string]int64{"freeNetLimit": 600, "freeNetUsed": 600, "NetLimit": 20, "NetUsed": 25, "EnergyLimit": rental.energyLimit, "EnergyUsed": 1000}
		case "/wallet/triggerconstantcontract":
			if in["function_selector"] == "balanceOf(address)" {
				out = map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{fmt.Sprintf("%064x", 250000000)}}
				break
			}
			from, token, args := in["owner_address"].(string), in["contract_address"].(string), in["parameter"].(string)
			if in["visible"] != false || len(from) != 42 || len(token) != 42 || len(args) != 128 || in["function_selector"] != "transfer(address,uint256)" {
				t.Error("unexpected TRC-20 transfer simulation request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			log := chainLog{Address: token[2:], Topics: []string{transferTopic, strings.Repeat("0", 24) + from[2:], args[:64]}, Data: args[64:]}
			reply := map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{strings.Repeat("0", 64)}, "energy_used": ledger.energyUsed, "logs": []chainLog{log}}
			if alterTransfer != nil {
				alterTransfer(reply)
			}
			out = reply
		case "/wallet/broadcasthex":
			wire, _ = hex.DecodeString(in["transaction"].(string))
			var tx core.Transaction
			if err := proto.Unmarshal(wire, &tx); err != nil {
				t.Error(err)
			}
			raw, _ := proto.Marshal(tx.RawData)
			h := sha256.Sum256(raw)
			hash = hex.EncodeToString(h[:])
			transactions[hash] = wire
			rental.attempts = append(rental.attempts, wire)
			ledger.resourceReads = 0
			if rental.dropReply {
				http.Error(w, "lost response", 503)
				return
			}
			out = map[string]any{"result": true, "txid": hash}
		case "/walletsolidity/gettransactioninfobyid":
			hash := in["value"].(string)
			ledger.receipts = append(ledger.receipts, hash)
			wire := transactions[hash]
			if rental.holdReceipt || wire == nil {
				emit(w, struct{}{})
				return
			}
			var tx core.Transaction
			proto.Unmarshal(wire, &tx)
			var tr core.TriggerSmartContract
			var logs []chainLog
			fee := 125_000
			if tx.RawData.Contract[0].Parameter.UnmarshalTo(&tr) == nil {
				fee = 230_000
				logs = []chainLog{{Address: hex.EncodeToString(tr.ContractAddress[1:]), Topics: []string{transferTopic, fmt.Sprintf("%064x", tr.OwnerAddress[1:]), hex.EncodeToString(tr.Data[4:36])}, Data: hex.EncodeToString(tr.Data[36:])}}
			}
			receipt := map[string]any{"result": "SUCCESS"}
			info := map[string]any{"id": hash, "blockNumber": 149, "receipt": receipt, "log": logs}
			switch {
			case !ledger.freeResources:
				info["fee"], receipt["net_fee"] = fee, fee
			case len(logs) == 0:
				info["fee"] = 0
			default:
				receipt["net_usage"] = 345
				receipt["energy_usage"], receipt["energy_usage_total"] = ledger.energyUsed, ledger.energyUsed
			}
			out = info
		default:
			if !strings.HasPrefix(r.URL.Path, "/v1/accounts/") {
				t.Errorf("unexpected TRON path %s", r.URL.Path)
			}
			out = map[string]any{"success": true, "data": []any{}}
		}
		emit(w, out)
	})
	m, _, local := fixtureClient(t, handler)
	n := networks[2]
	n.rpc = local.rpc
	n.indexer = local.indexer
	s := NewSession(t.TempDir(), bridge(m))
	s.catalog = []Network{n}
	defer s.Close()
	populate(t, s)
	to := address.Address(append([]byte{0x41}, bytes.Repeat([]byte{0x11}, 20)...)).String()
	for _, asset := range n.Assets {
		q := run(t, s, Command{Action: "quote", Network: n.ID, Asset: asset.key(), To: to, Amount: "1.25"}).(Quote)
		if q.Tron == nil || q.Tron.Resources.Energy != 39000 || q.Tron.Resources.FreeBandwidth != 0 || q.Tron.Resources.StakedBandwidth != 0 || (q.Tron.Energy > 0) != (asset.Contract != "") {
			t.Fatalf("incorrect TRON resource quote: %+v", q.Tron)
		}
		if q.Fee == "0 TRX" {
			t.Fatal("resource cost missing")
		}
		run(t, s, Command{Action: "send", Network: n.ID, QuoteID: q.ID, PIN: testPIN})
		var tx core.Transaction
		proto.Unmarshal(wire, &tx)
		raw, _ := proto.Marshal(tx.RawData)
		h := sha256.Sum256(raw)
		pub, err := crypto.SigToPub(h[:], tx.Signature[0])
		if err != nil || address.PubkeyToAddress(*pub).String() != q.From || len(tx.RawData.Contract) != 1 {
			t.Fatal("TRON signature mismatch")
		}
		contract := tx.RawData.Contract[0]
		if asset.Contract == "" {
			var tr core.TransferContract
			err = contract.Parameter.UnmarshalTo(&tr)
			if err != nil || tr.Amount != 1250000 || address.Address(tr.ToAddress).String() != to {
				t.Fatal("TRX payload mismatch")
			}
		} else {
			var tr core.TriggerSmartContract
			err = contract.Parameter.UnmarshalTo(&tr)
			if err != nil || tr.CallValue != 0 || tx.RawData.FeeLimit != 7800000 || address.Address(tr.ContractAddress).String() != n.Assets[1].Contract || !bytes.Equal(tr.Data, abiCall("a9059cbb", bytes.Repeat([]byte{0x11}, 20), big.NewInt(1250000).Bytes())) {
				t.Fatal("TRC20 payload mismatch")
			}
		}
		run(t, s, Command{Action: "sync", Network: n.ID})
		if r := s.vault.data.Cache[n.ID].Resources; r == nil || r.Energy != 39000 || r.EnergyLimit != 40000 || r.FreeBandwidthLimit != 600 || r.StakedBandwidthLimit != 20 || r.At == 0 {
			t.Fatalf("missing cached resources: %+v", r)
		}
		if s.vault.data.Payments[len(s.vault.data.Payments)-1].State != "confirmed" {
			t.Fatal("receipt missing")
		}
	}
	t.Run("USDT simulation safeguards", func(t *testing.T) {
		defer func() { alterTransfer = nil }()
		q := Command{Action: "quote", Network: n.ID, Asset: tronUSDT.key(), To: to, Amount: "1.25"}
		for name, change := range map[string]func(map[string]any){
			"no event":        func(r map[string]any) { delete(r, "logs") },
			"wrong contract":  func(r map[string]any) { r["logs"].([]chainLog)[0].Address = strings.Repeat("aa", 20) },
			"wrong sender":    func(r map[string]any) { r["logs"].([]chainLog)[0].Topics[1] = strings.Repeat("0", 64) },
			"wrong recipient": func(r map[string]any) { r["logs"].([]chainLog)[0].Topics[2] = strings.Repeat("0", 64) },
			"wrong amount":    func(r map[string]any) { r["logs"].([]chainLog)[0].Data = strings.Repeat("0", 64) },
			"failed TVM": func(r map[string]any) {
				r["transaction"] = map[string]any{"ret": []map[string]string{{"ret": "FAILED"}}}
			},
			"reverted TVM": func(r map[string]any) {
				r["transaction"] = map[string]any{"ret": []map[string]string{{"contractRet": "REVERT"}}}
			},
		} {
			t.Run(name, func(t *testing.T) { alterTransfer = change; rejects(t, s, q) })
		}
		alterTransfer = nil
		lookalike := tronUSDT
		lookalike.Contract = to
		intent := Intent{Network: n.ID, Asset: lookalike.key(), From: s.vault.addresses.TRON, To: to, Amount: "1.25"}
		if _, err := (node{n, s.client}).tronDraft(t.Context(), intent, lookalike, big.NewInt(1250000), false); err == nil || err.Error() != "代币合约拒绝转账" {
			t.Fatalf("another token's false return was not rejected: %v", err)
		}
	})
	t.Run("batch simulation before and after rent", func(t *testing.T) {
		defer func() { alterTransfer = nil }()
		attempts := len(rental.attempts)
		task := BatchTask{ID: "simulation", Network: n.ID, From: s.vault.addresses.TRON, Mode: "rent", State: "running",
			FeeLimit: "50", FeeUsed: "0", FeePaid: "0", RentalAddress: tierTestAddress(4), RentalAmount: "2",
			Rows: []BatchRow{{State: "confirmed"}, {BatchItem: BatchItem{To: to, Amount: "1.25"}, State: "waiting"}}}
		c := node{n, s.client}
		alterTransfer = func(reply map[string]any) {
			reply["result"] = map[string]any{"result": false, "code": "SERVER_BUSY"}
		}
		_, err := c.estimateBatch(t.Context(), task)
		if err == nil || !strings.Contains(err.Error(), "第 2 笔 · 本次租金尚未支付 · 代币转账模拟失败") || !interruptedNodeRequest(err) {
			t.Fatalf("estimate lost row or phase: %v", err)
		}
		r := &batchRun{node: c}
		for _, expected := range []time.Duration{3 * time.Second, 6 * time.Second, -1} {
			plan, err := c.batchPlan(t.Context(), task, []int{1}, false)
			if err == nil || plan != nil {
				t.Fatal("busy response accepted")
			}
			if delay, cause := r.retryDraft(err); delay != expected || (cause != nil) != (expected < 0) {
				t.Fatalf("unexpected pre-rent retry: %s, %v", delay, cause)
			}
		}
		alterTransfer = nil
		plan, err := c.batchPlan(t.Context(), task, []int{1}, false)
		if err != nil || plan.kind != "rental" {
			t.Fatalf("fresh rental preflight: %v", err)
		}
		alterTransfer = func(map[string]any) { missingBaseline = true }
		if plan, err := c.batchPlan(t.Context(), task, []int{1}, false); plan != nil || !errors.Is(err, errBatchResourceData) || len(rental.attempts) != attempts {
			t.Fatalf("missing delegation baseline was treated as zero: %v", err)
		}
		row := &task.Rows[1]
		row.State, row.RentalHash, row.RentalPaidAt = "energy", "paid-rent", nowMS()
		alterTransfer = func(reply map[string]any) {
			reply["transaction"] = map[string]any{"ret": []map[string]string{{"contractRet": "REVERT"}}}
		}
		_, err = c.estimateBatch(t.Context(), task)
		if err == nil || !strings.Contains(err.Error(), "第 2 笔 · 租金已付，保留原租单") || !strings.Contains(err.Error(), "REVERT") {
			t.Fatalf("paid lease lost its failure reason: %v", err)
		}
		if delay, cause := r.retryRead(time.Now().Add(time.Minute), err); delay >= 0 || cause == nil {
			t.Fatal("revert retried")
		}
		alterTransfer = nil
		var shortage batchEnergyShortfall
		if plan, err := c.batchPlan(t.Context(), task, []int{1}, false); !errors.As(err, &shortage) || plan != nil || row.RentalHash != "paid-rent" || len(rental.attempts) != attempts {
			t.Fatalf("simulation disturbed the original rental: %v", err)
		}
		// A positive quote is insufficient if the final resource read drops
		// to zero before signing, even with an increased delegated balance.
		row.RentalPaidAt = time.Now().Add(-10 * time.Minute).UnixMilli()
		oldLimit, oldStake := rental.energyLimit, rental.delegated
		defer func() { rental.energyLimit, rental.delegated = oldLimit, oldStake }()
		rental.energyLimit, rental.delegated = 150_000, 80_000_000
		alterTransfer = func(map[string]any) { rental.energyLimit = 0 }
		if plan, err := c.batchPlan(t.Context(), task, []int{1}, false); !errors.Is(err, errBatchStakeChanged) || plan != nil {
			t.Fatalf("conflicting resource reads must wait for a fresh quote: %v", err)
		}
		alterTransfer = nil
		rental.energyLimit = 150_000
		if plan, err := c.batchPlan(t.Context(), task, []int{1}, false); err != nil || plan == nil || plan.kind != "payment" {
			t.Fatalf("consistent energy and delegation did not unlock the transfer: %v", err)
		}
	})
	t.Run("rental", func(t *testing.T) { testRentalPayments(t, s, n, to, &rental) })
	funded = false
	rejects(t, s, Command{Action: "quote", Network: n.ID, Asset: "native", To: to, Amount: "1"})
	badAccount = true
	c := node{n, s.client}
	if _, err := c.account(context.Background(), to); err == nil {
		t.Fatal("node error mistaken for inactive wallet")
	}
	s.Close()
	ledger.mu.Lock()
	badAccount, funded = false, true
	ledger.mu.Unlock()
	t.Run("paired PIN", func(t *testing.T) { ledger.testPaired(t, bridge(m), n, to, false) })
	t.Run("paired quick", func(t *testing.T) { ledger.testPaired(t, bridge(m), n, to, true) })
	t.Run("paired request count", func(t *testing.T) { ledger.testPairedRequests(t, bridge(m), n, to) })
	t.Run("batch request count", func(t *testing.T) { ledger.testBatchTraffic(t, bridge(m), n, to) })
	t.Run("batch API fallback", func(t *testing.T) { ledger.testBatchAPIFallback(t, bridge(m), to) })
	t.Run("batch rental recovery", func(t *testing.T) { ledger.testBatchRecovery(t, bridge(m), n, to) })
	t.Run("batch rental renewal", func(t *testing.T) { ledger.testBatchRenewal(t, bridge(m), n, to) })
	t.Run("batch legacy fee recovery", func(t *testing.T) { ledger.testLegacyBatchFees(t, bridge(m), n, to) })
}

func TestConfirmedTokenRequiresMatchingLog(t *testing.T) {
	n := networks[0]
	e := Entry{Activity: Activity{From: "0x1111111111111111111111111111111111111111", To: "0x2222222222222222222222222222222222222222", Amount: "1", Asset: networks[0].Assets[1].key()}}
	if n.paid(e, nil) != "unverified" {
		t.Fatal("receipt status alone confirmed a token transfer")
	}
	log := chainLog{Address: n.Assets[1].Contract, Topics: []string{transferTopic, fmt.Sprintf("%064x", common.HexToAddress(e.From).Bytes()), fmt.Sprintf("%064x", common.HexToAddress(e.To).Bytes())}, Data: fmt.Sprintf("%064x", 1000000)}
	if n.paid(e, []chainLog{log}) != "confirmed" {
		t.Fatal("valid transfer missing")
	}
	log.Data = fmt.Sprintf("%064x", 999999)
	if n.paid(e, []chainLog{log}) != "unverified" {
		t.Fatal("different transfer amount accepted")
	}
}

// Cancelling a refresh for a context switch must keep the last complete snapshot.
func TestInterruptedRefreshKeepsSnapshot(t *testing.T) {
	tokenCall := make(chan struct{})
	m, _, n := fixtureClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			emit(w, map[string]any{"items": []any{}})
			return
		}
		var method struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&method); err != nil {
			return
		}
		switch method.Method {
		case "eth_chainId", "eth_getBalance":
			emit(w, map[string]any{"result": "0x1"})
		case "eth_call":
			close(tokenCall)
			select {
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
		default:
			t.Errorf("unexpected method %s", method.Method)
		}
	}))
	s := NewSession(t.TempDir(), bridge(m))
	defer s.Close()
	s.catalog = []Network{n}
	populate(t, s)
	if err := s.vault.change(func(d *accountState) {
		d.Cache[n.ID] = Snapshot{Balances: map[string]Balance{"native": {Value: "9", At: 123}}, HistoryAt: 123}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Execute(ctx, Command{Action: "sync", Network: n.ID}); done <- err }()
	select {
	case <-tokenCall:
	case <-time.After(4 * time.Second):
		t.Fatal("balance query did not reach token")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not yield")
	}
	v := run(t, s, Command{Action: "view"}).(View)
	if v.Snapshot.Balances["native"].Value != "9" || v.Snapshot.HistoryAt != 123 {
		t.Fatal("interrupted query overwrote snapshot")
	}
}
