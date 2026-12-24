package wallet

import (
	"bytes"
	"encoding/json"
	"math/big"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"github.com/shanshuiapi/shanshui-zifang/internal/route"
	"google.golang.org/protobuf/proto"
)

func quickFixture(t *testing.T, network string) (*Session, Command) {
	t.Helper()
	s := NewSession(t.TempDir(), nil)
	t.Cleanup(s.Close)
	run(t, s, Command{Action: "import", Name: "免密回归", Words: publicWords, Password: testPassword})
	view := run(t, s, Command{Action: "network", Network: network}).(View)
	return s, Command{Action: "quick-save", ID: view.Open.ID, Number: 1, Network: network}
}

func checkQuickQuote(t *testing.T, s *Session, d *draft, allowed bool, reason string) {
	t.Helper()
	s.quickQuote(d)
	if d.QuickAllowed != allowed || d.QuickReason != reason {
		t.Fatalf("quick quote got %t %q, want %t %q", d.QuickAllowed, d.QuickReason, allowed, reason)
	}
}

func TestQuickPaymentBookAndSigning(t *testing.T) {
	s, q := quickFixture(t, "bsc")
	const recipientAddress = "0x0000000000000000000000000000000000000011"
	current := s.quickProfile()
	current.Contacts = []QuickContact{{Name: "常用测试地址", Address: recipientAddress}}
	q.Quick = &QuickSettings{q.Network: current}
	view := run(t, s, q).(View)
	if view.Quick.Active || view.Quick.Contacts[0].Trusted {
		t.Fatal("ordinary address granted access")
	}
	rejects(t, s, q) // no stale replacements
	current = view.Quick.QuickProfile
	current.Contacts[0].Trusted = true
	q.Quick = &QuickSettings{q.Network: current}
	rejects(t, s, q)
	if s.quickProfile().Contacts[0].Trusted {
		t.Fatal("view changed journal")
	}
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	q.Action, q.PIN = "quick-enable", testPIN
	current.Limits.Total = "11"
	current.Limits.MaxFee = "0.0001"
	q.Quick = &QuickSettings{q.Network: current}
	view = run(t, s, q).(View)
	if !view.Quick.Active || view.Quick.Remaining != "11" {
		t.Fatal("missing scoped authorization")
	}
	c := node{Network: s.network}
	build := func(amount string, price int64) *draft {
		t.Helper()
		value, err := parseAmount(amount, bscUSDT.Decimals)
		if err != nil {
			t.Fatal(err)
		}
		token := common.HexToAddress(bscUSDT.Contract)
		target := common.HexToAddress(recipientAddress)
		tx := types.NewTx(&types.LegacyTx{To: &token, Gas: 100000, GasPrice: big.NewInt(price), Data: abiCall("a9059cbb", target.Bytes(), value.Bytes())})
		raw, err := tx.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return &draft{unsigned: raw, Quote: Quote{Intent: Intent{"bsc", bscUSDT.key(), view.Addresses.EVM, recipientAddress, amount}, Expires: nowMS() + 60000}}
	}
	ordinary := build("10", 1000000000)
	checkQuickQuote(t, s, ordinary, true, "")
	checkQuickQuote(t, s, build("10.000000000000000001", 1), false, "超过单笔免密上限 10 USDT")
	checkQuickQuote(t, s, build("10", 1000000001), false, "转账网络费上限超过免密设置的 0.0001 BNB")
	untrusted := *ordinary
	untrusted.To = "0x0000000000000000000000000000000000000012"
	checkQuickQuote(t, s, &untrusted, false, "该收款人未获免密授权")
	native := *ordinary
	native.Asset = "native"
	checkQuickQuote(t, s, &native, false, "免密仅适用于本网络的内置 USDT")
	for _, change := range []func(*draft){
		func(d *draft) { d.To = "0x0000000000000000000000000000000000000012" },
		func(d *draft) { d.Asset = "native" },
		func(d *draft) { d.Network = "ethereum" },
		func(d *draft) { d.Expires = nowMS() },
		func(d *draft) { d.Amount = "1" }, // displayed amount no longer matches wire
	} {
		mutated := *ordinary
		change(&mutated)
		if _, _, err := s.signQuick(&mutated, c); err == nil {
			t.Fatal("altered transfer was signed")
		}
	}
	if s.quickView().Used != "0" {
		t.Fatal("rejected attempt consumed budget")
	}
	for _, d := range []*draft{ordinary, build("1", 1)} {
		if _, _, err := s.signQuick(d, c); err != nil {
			t.Fatal(err)
		}
		if err := s.vault.change(func(data *accountState) { data.recordQuick(c.ID, *d.quickDebit) }); err != nil {
			t.Fatal(err)
		}
		if d == ordinary {
			checkQuickQuote(t, s, build("1.000000000000000001", 1), false, "今日剩余免密额度仅 1 USDT")
		}
	}
	checkQuickQuote(t, s, build("0.000000000000000001", 1), false, "今日免密额度已用完")
	if v := s.quickView(); v.Remaining != "0" || v.Used != "11" {
		t.Fatal("daily limit not enforced")
	}
	path, err := s.vault.path(q.ID)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := os.ReadFile(path)
	if err != nil || bytes.Contains(encrypted, []byte(recipientAddress)) || bytes.Contains(encrypted, []byte("常用测试地址")) {
		t.Fatal("unencrypted contact")
	}
	q.Quick = &QuickSettings{q.Network: s.quickProfile()}
	if v := run(t, s, q).(View); v.Quick.Remaining != "0" {
		t.Fatal("new grant reset today's amount")
	}
	key := s.quick.key
	if v := run(t, s, Command{Action: "add-account"}).(View); v.Quick.Used != "0" {
		t.Fatal("usage crossed child accounts")
	}
	if key.D.Sign() != 0 || s.quick != nil || len(s.quickProfile().Contacts) != 0 {
		t.Fatal("grant or contacts crossed accounts")
	}
	run(t, s, Command{Action: "select-account", Number: 1})
	run(t, s, q)
	key = s.quick.key
	InvalidatePaymentGrants()
	checkQuickQuote(t, s, ordinary, false, "")
	if key.D.Sign() != 0 {
		t.Fatal("invalidated grant retained signing key")
	}
	run(t, s, Command{Action: "lock"})
	reopened := run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword}).(View)
	if reopened.Quick.Active || !reopened.Quick.Contacts[0].Trusted || reopened.Quick.Used != "11" || reopened.Quick.Remaining != "0" {
		t.Fatal("incorrect authorization recovery")
	}
}

func TestQuickDailyUsageRollover(t *testing.T) {
	// Legacy settings kept a per-grant duration and count. Only the two
	// amount limits carry forward. Day boundaries follow the local calendar.
	raw := []byte(`{"ID":"old","Cache":{},"Quick":{"tron":{"Limits":{"Single":"3.5","Total":"70","Minutes":1,"Count":2,"MaxFee":"20"}}}}`)
	state, err := decodeAccountState(raw, "old")
	if err != nil {
		t.Fatal(err)
	}
	limits := state.Quick["tron"].Limits
	if limits.Single != "3.5" || limits.Total != "70" {
		t.Fatal("legacy limits lost")
	}
	local := time.FixedZone("test", 8*60*60)
	before := time.Date(2026, time.December, 31, 23, 59, 59, 0, local)
	after := before.Add(time.Second)
	usage, ok := state.dailyUsage("tron", before)
	if !ok || usage.USDT.Sign() != 0 || usage.Day != "2026-12-31" {
		t.Fatal("unexpected initial daily usage")
	}
	usage.USDT = big.NewInt(3500000)
	usage.Rental = big.NewInt(2100000)
	state.recordQuick("tron", usage)
	if other, ok := state.dailyUsage("bsc", before); !ok || other.USDT.Sign() != 0 {
		t.Fatal("usage shared between networks")
	}
	if same, ok := state.dailyUsage("tron", before); !ok || same.USDT.Cmp(usage.USDT) != 0 || same.Rental.Cmp(usage.Rental) != 0 {
		t.Fatal("same-day usage changed")
	}
	next, ok := state.dailyUsage("tron", after)
	if !ok || next.USDT.Sign() != 0 || next.Rental.Sign() != 0 || next.Day != "2027-01-01" {
		t.Fatal("local midnight did not restore both budgets")
	}
	state.recordQuick("tron", next)
	if _, ok := state.dailyUsage("tron", before); ok {
		t.Fatal("rolling clock back opened another budget")
	}
}

func TestQuickRentalBoundToReviewedTransfer(t *testing.T) {
	s, q := quickFixture(t, "tron")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	testAddress := func(b byte) string {
		return address.Address(append([]byte{0x41}, bytes.Repeat([]byte{b}, 20)...)).String()
	}
	vendor, recipient := testAddress(0x22), testAddress(0x11)
	q.To, q.Amount, q.Action = vendor, "2", "set-rental"
	run(t, s, q)
	profile := s.quickProfile()
	profile.Contacts = []QuickContact{{Name: "受信测试地址", Address: recipient, Trusted: true}}
	profile.Limits.AllowRental = true
	profile.Limits.MaxFee = "10.5"
	profile.Limits.RentalSingle, profile.Limits.RentalTotal = "2", "3"
	q.Action, q.PIN, q.Quick = "quick-enable", testPIN, &QuickSettings{q.Network: profile}
	wrong := q
	wrong.To = recipient
	rejects(t, s, wrong)
	view := run(t, s, q).(View)
	makeDraft := func(asset Asset, to, amount string, limit int64, ceiling string) *draft {
		t.Helper()
		value, err := parseAmount(amount, asset.Decimals)
		if err != nil {
			t.Fatal(err)
		}
		contract, err := tronContract(asset, view.Addresses.TRON, to, value)
		if err != nil {
			t.Fatal(err)
		}
		end := nowMS() + 120000
		raw, err := proto.Marshal(&core.TransactionRaw{Expiration: end, FeeLimit: limit, Contract: []*core.Transaction_Contract{contract}})
		if err != nil {
			t.Fatal(err)
		}
		return &draft{unsigned: raw, txExpires: end, Quote: Quote{Intent: Intent{"tron", asset.key(), view.Addresses.TRON, to, amount}, Expires: nowMS() + 60000, FeeCeiling: ceiling, Tron: &TronEstimate{}}}
	}
	transfer := makeDraft(tronUSDT, recipient, "6", 10_000_000, "10.2")
	transfer.Tron.Energy = 65000
	transfer.Tron.ShortTRX = true
	checkQuickQuote(t, s, transfer, false, "TRX 余额不足以支付预计网络费")
	transfer.Tron.ShortTRX = false
	rent := makeDraft(s.network.native(), vendor, "2", 0, "0.3")
	rent.rental = &rentalWait{Required: 65000}
	checkQuickQuote(t, s, rent, false, "单独租用能量不在免密范围内")
	if s.quickRentalAllowed(transfer, rent) {
		t.Fatal("standalone rent covered by grant")
	}
	rent.linked = transfer
	single := s.quick.rentalSingle
	s.quick.rentalSingle = nil
	checkQuickQuote(t, s, rent, false, "本次免密未包含配套能量租赁")
	s.quick.rentalSingle = big.NewInt(1_000_000)
	checkQuickQuote(t, s, rent, false, "超过单次免密租金上限 1 TRX")
	s.quick.rentalSingle = single
	rent.FeeCeiling = "0.300001"
	checkQuickQuote(t, s, rent, false, "转账和租金的网络费上限合计超过免密设置的 10.5 TRX")
	if s.quickRentalAllowed(transfer, rent) {
		t.Fatal("excess combined fee")
	}
	rent.FeeCeiling = "0.3"
	transfer.FeeCeiling = "1"
	if s.quickRentalAllowed(transfer, rent) {
		t.Fatal("ignored signed fee limit")
	}
	transfer.FeeCeiling = "10.2"
	if !s.quickRentalAllowed(transfer, rent) {
		t.Fatal("linked rental rejected")
	}
	checkQuickQuote(t, s, rent, true, "")
	_, _, err := s.signPayment(t.Context(), rent, node{Network: s.network}, Command{UseQuick: true, epoch: paymentEpoch.Load()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.vault.change(func(data *accountState) { data.recordQuick("tron", *rent.quickDebit) }); err != nil {
		t.Fatal(err)
	}
	after := s.quickView()
	if after.Remaining != "44" || after.RemainingRental != "1" || after.Used != "6" || s.quickRentalAllowed(transfer, rent) {
		t.Fatal("rental and transfer not reserved together")
	}
	checkQuickQuote(t, s, rent, false, "今日剩余免密租金额度仅 1 TRX")
	if s.paired == nil || s.paired.intent != transfer.Intent || s.paired.expires > time.Now().Add(5*time.Minute).UnixMilli() {
		t.Fatal("paired payment not bounded by grant")
	}
	s.paired.hash = "rent"
	s.vault.data.Payments = []Entry{{Network: "tron", Activity: Activity{Hash: "rent", State: "confirmed"}}}
	transfer.rentalHash = "rent"
	transfer.Tron.Resources.Energy = transfer.Tron.Energy
	for _, fee := range []string{"10.199999", "10.200001", "10.2"} {
		transfer.FeeCeiling = fee
		if s.pairMatches(transfer) != (fee == "10.2") {
			t.Fatalf("paired payment did not require the exact reviewed fee ceiling with %s TRX", fee)
		}
	}
	pairedKey, quickKey := s.paired.key, s.quick.key
	q.Action = "quick-disable"
	run(t, s, q)
	if pairedKey.D.Sign() != 0 || quickKey.D.Sign() != 0 || s.quick != nil || s.paired != nil {
		t.Fatal("manual revoke retained a signing key")
	}
}

type quickReady struct{ Link }

func (quickReady) Status() route.Status { return route.Status{State: string(route.StateReady)} }

func TestQuickSendReservesAmbiguousBroadcast(t *testing.T) {
	s, q := quickFixture(t, "bsc")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	profile := s.quickProfile()
	profile.Limits.TrustedOnly = false
	q.Action, q.PIN, q.Quick = "quick-enable", testPIN, &QuickSettings{q.Network: profile}
	run(t, s, q)
	broadcasts := 0
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Fatal(err)
		}
		var result string
		switch call.Method {
		case "eth_chainId":
			result = "0x38"
		case "eth_call":
			result = "0x00000000000000000000000000000000000000000000003635c9adc5dea00000"
		case "eth_getBalance":
			result = "0x3635c9adc5dea00000"
		case "eth_estimateGas":
			result = "0xc350"
		case "eth_gasPrice":
			result = "0x3b9aca00"
		case "eth_getTransactionCount":
			result = "0x1"
		case "eth_getTransactionReceipt":
			InvalidatePaymentGrants()
			return apiReply(map[string]any{"result": nil}, http.StatusOK), nil
		case "eth_sendRawTransaction":
			broadcasts++
			if len(s.vault.data.Payments) != 1 || len(s.vault.data.Payments[0].Raw) == 0 {
				t.Fatal("broadcast before signed journal entry")
			}
			return apiReply(nil, http.StatusBadGateway), nil
		default:
			t.Fatalf("unexpected method %s", call.Method)
		}
		return apiReply(map[string]string{"result": result}, http.StatusOK), nil
	})}
	payment := Command{Action: "quote", Network: "bsc", Asset: bscUSDT.key(), To: "0x0000000000000000000000000000000000000015", Amount: "8"}
	over := payment
	over.Amount = "11"
	if denied := run(t, s, over).(Quote); denied.QuickAllowed || denied.QuickReason != "超过单笔免密上限 10 USDT" {
		t.Fatal("over-limit quote lost its reason")
	}
	previous := run(t, s, payment).(Quote)
	q.Quick = &QuickSettings{q.Network: s.quickProfile()}
	run(t, s, q)
	rejects(t, s, Command{Action: "send", QuoteID: previous.ID, Network: q.Network, UseQuick: true})
	if broadcasts != 0 || s.quickView().Used != "0" {
		t.Fatal("reauthorization let a previous quote consume the new grant")
	}
	quote := run(t, s, payment).(Quote)
	if !quote.QuickAllowed || quote.QuickReason != "" {
		t.Fatal("explicit all-recipient grant not active")
	}
	submit := Command{Action: "send", QuoteID: quote.ID, Network: q.Network, UseQuick: true}
	// Block writes without altering the encrypted test wallet. Neither the
	// payment nor its debit may be visible if saving the journal fails.
	dir := s.vault.dir
	s.vault.dir = t.TempDir() + "/file"
	if err := os.WriteFile(s.vault.dir, []byte("read-only fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	rejects(t, s, submit)
	s.vault.dir = dir
	if broadcasts != 0 || s.quickView().Used != "0" || len(s.vault.data.Payments) != 0 {
		t.Fatal("failed journal write charged quota or broadcast")
	}
	result := run(t, s, submit).(View)
	if result.Transfer.State != "unknown" || result.Quick.Remaining != "42" || result.Quick.Used != "8" {
		t.Fatal("ambiguous broadcast did not consume budget")
	}
	rejects(t, s, submit)
	rejects(t, s, payment)
	if broadcasts != 1 {
		t.Fatal("duplicate broadcast")
	}
	key := s.quick.key
	run(t, s, Command{Action: "network", Network: "tron"})
	if s.quick != nil || key.D.Sign() != 0 {
		t.Fatal("grant survived network switch")
	}
	run(t, s, Command{Action: "network", Network: "bsc"})
	if used := s.quickView().Used; used != "8" {
		t.Fatalf("network switch reset daily usage to %s", used)
	}
	beforeLock := paymentEpoch.Load()
	replay := Command{Action: "retry", Network: "bsc", Hash: result.Transfer.Hash, PIN: testPIN}
	if _, err := s.Execute(t.Context(), replay); err != errPaymentInvalidated || broadcasts != 1 {
		t.Fatal("lock while checking a receipt failed to stop replay", err, broadcasts)
	}
	// Simulate a notification between the atomic save and the first broadcast.
	entry := s.vault.data.Payments[0]
	saved, err := s.submit(t.Context(), node{s.network, s.client}, entry, beforeLock)
	if err != nil || broadcasts != 1 {
		t.Fatal("transaction broadcast after lock", err, broadcasts)
	}
	if tr := saved.(View).Transfer; tr.Hash != entry.Hash || tr.Warning == "" || !saved.(View).Payments[0].CanRetry {
		t.Fatal("signed transaction was not preserved for review")
	}
	s.Close()
	restored := run(t, s, Command{Action: "unlock", ID: q.ID, Password: testPassword}).(View)
	if restored.Quick.Active || restored.Quick.Used != "8" || restored.Quick.Remaining != "42" {
		t.Fatal("reopen lost usage or restored the old key")
	}
	profile = s.quickProfile()
	profile.Limits.Single, profile.Limits.Total = "2", "7"
	q.Quick = &QuickSettings{q.Network: profile}
	if v := run(t, s, q).(View); v.Quick.Remaining != "0" || v.Quick.Used != "8" {
		t.Fatal("lower limit erased previous usage")
	}
	profile = s.quickProfile()
	profile.Limits.Total = "12"
	q.Quick = &QuickSettings{q.Network: profile}
	if v := run(t, s, q).(View); v.Quick.Remaining != "4" || v.Quick.Used != "8" {
		t.Fatal("raising limit granted another full budget")
	}
}

func TestQuickRevokedOnCustomNetworkAndPINLockout(t *testing.T) {
	s, q := quickFixture(t, "bsc")
	run(t, s, Command{Action: "set-pin", Password: testPassword, PIN: testPIN})
	profile := s.quickProfile()
	profile.Limits.TrustedOnly = false
	q.Action, q.PIN, q.Quick = "quick-enable", testPIN, &QuickSettings{q.Network: profile}
	run(t, s, q)
	key := s.quick.key
	s.link = quickReady{}
	s.client = &http.Client{Transport: testAPITransport(func(r *http.Request) (*http.Response, error) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Fatal(err)
		}
		if call.Method == "eth_chainId" {
			return apiReply(map[string]string{"result": "0x3039"}, http.StatusOK), nil
		}
		return apiReply(map[string]any{"result": map[string]string{"number": "0x10"}}, http.StatusOK), nil
	})}
	custom := run(t, s, Command{Action: "add-network", Network: "bsc", Name: "Test", Native: "TEST", Chain: "12345", RPC: "https://rpc.wallet.invalid"}).(View)
	if custom.Network != "evm-12345" || s.quick != nil || key.D.Sign() != 0 {
		t.Fatal("adding a network retained the old authorization")
	}
	run(t, s, Command{Action: "network", Network: "bsc"})
	q.Quick = &QuickSettings{q.Network: s.quickProfile()}
	run(t, s, q)
	key = s.quick.key
	for range pinLimit {
		if _, err := s.paymentSeed("000000"); err == nil {
			t.Fatal("wrong PIN accepted")
		}
	}
	if s.quick != nil || key.D.Sign() != 0 {
		t.Fatal("PIN lockout must wipe the key before the next view refresh")
	}
}
