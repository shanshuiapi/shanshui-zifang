package wallet

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/fbsobreira/gotron-sdk/pkg/address"
	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"google.golang.org/protobuf/proto"
)

type rentalFixture struct {
	balance, energyLimit, delegated int64
	holdReceipt, dropReply          bool
	attempts                        [][]byte
}

func testRentalPayments(t *testing.T, s *Session, n Network, payee string, f *rentalFixture) {
	id := s.vault.account.ID
	vendor := address.Address(append([]byte{0x41}, bytes.Repeat([]byte{0x22}, 20)...)).String()
	scoped := func(action string) Command { return Command{Action: action, Network: n.ID, ID: id, Number: 1} }
	preset := scoped("set-rental")
	preset.To = vendor
	preset.Amount = "1.000000"
	preset.Auto = true
	wrong := preset
	wrong.Number = 2
	rejects(t, s, wrong)
	wrong = preset
	wrong.Network = "nile"
	rejects(t, s, wrong)
	wrong = preset
	wrong.ID = "another-wallet"
	rejects(t, s, wrong)
	wrong = preset
	wrong.To = s.vault.addresses.TRON
	rejects(t, s, wrong)
	v := run(t, s, preset).(View)
	if v.Rental == nil || !v.Rental.Auto || v.Rental.Amount != "1" || v.Rental.Address != vendor {
		t.Fatal("invalid saved preset")
	}
	v = run(t, s, Command{Action: "add-account"}).(View)
	if v.Rental != nil {
		t.Fatal("rental settings leaked to another child")
	}
	run(t, s, Command{Action: "select-account", Number: 1})
	for _, other := range networks {
		if other.Tron && other.Test {
			s.catalog = append(s.catalog, other)
			v = run(t, s, Command{Action: "network", Network: other.ID}).(View)
			if v.Rental != nil {
				t.Fatal("rental settings leaked to testnet")
			}
			run(t, s, Command{Action: "network", Network: n.ID})
			break
		}
	}
	f.balance = 1600000 // Enough for the preset rent and its bandwidth, too little for the token's direct energy burn.
	token := Command{Action: "quote", Network: n.ID, To: payee, Amount: "1.25", Asset: n.Assets[1].key()}
	original := run(t, s, token).(Quote)
	if !original.Tron.ShortTRX {
		t.Fatal("rental option missing for unaffordable direct burn")
	}
	send := func(q Quote, pin string) Command {
		return Command{Action: "send", Network: n.ID, QuoteID: q.ID, PIN: pin}
	}
	rejects(t, s, send(original, testPIN))
	start := len(f.attempts)
	rent := scoped("quote-rental")
	rent.Energy = original.Tron.Energy
	t.Run("paired quote retry and session lock", func(t *testing.T) {
		paired := rent
		paired.QuoteID = original.ID
		upstream := s.client.Transport
		defer func() { s.client.Transport = upstream }()
		s.client.Transport = testAPITransport(func(*http.Request) (*http.Response, error) {
			return apiReply(nil, http.StatusServiceUnavailable), nil
		})
		rejects(t, s, paired)
		s.client.Transport = upstream
		quote := run(t, s, paired).(Quote)
		if quote.LinkedTransfer == nil || quote.LinkedTransfer.ID != original.ID {
			t.Fatal("retry lost the reviewed transfer")
		}
		s.client.Transport = testAPITransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/wallet/getaccountresource" {
				InvalidatePaymentGrants()
			}
			return upstream.RoundTrip(r)
		})
		if _, err := s.Execute(t.Context(), send(quote, testPIN)); err != errPaymentInvalidated || len(f.attempts) != start || s.paired != nil {
			t.Fatal("lock during resource check failed to stop rent", err)
		}
		s.client.Transport = upstream
		rejects(t, s, send(quote, testPIN))
		rejects(t, s, paired)
	})
	t.Run("paired quotes expire together", func(t *testing.T) {
		original := run(t, s, token).(Quote)
		s.draft.Expires = nowMS() + 30_000
		paired := rent
		paired.QuoteID = original.ID
		quote := run(t, s, paired).(Quote)
		if quote.LinkedTransfer == nil || quote.Expires != quote.LinkedTransfer.Expires {
			t.Fatal("rental outlived the token quote")
		}
		// Let the original quote expire during the final resource check.
		upstream := s.client.Transport
		defer func() { s.client.Transport = upstream }()
		s.client.Transport = testAPITransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/wallet/getaccountresource" {
				s.draft.linked.Expires = nowMS() - 1
			}
			return upstream.RoundTrip(r)
		})
		rejects(t, s, send(quote, testPIN))
		if len(f.attempts) != start || s.paired != nil || s.waitingRental() >= 0 {
			t.Fatal("expired token quote caused a rent payment or grant")
		}
	})
	rent.To = payee
	rent.Amount = "99" // Only the saved preset may determine the actual payment.
	q := run(t, s, rent).(Quote)
	if q.Asset != "native" || q.From != s.vault.addresses.TRON || q.To != vendor || q.Amount != "1" {
		t.Fatal("bad rent intent", q.Intent)
	}
	f.energyLimit = 90000
	rejects(t, s, send(q, testPIN))
	rejects(t, s, rent)
	f.energyLimit = 40000
	q = run(t, s, rent).(Quote)
	rejectPINBeforeRPC(t, s, send(q, "000000"))
	if len(f.attempts) != start {
		t.Fatal("quote, sufficient energy, or wrong PIN broadcast a payment")
	}
	f.dropReply = true
	f.holdReceipt = true
	v = run(t, s, send(q, testPIN)).(View)
	hash := v.Transfer.Hash
	if v.Transfer.State != "unknown" || v.WaitingRental == nil || v.WaitingRental.Hash != hash {
		t.Fatal("lost original rental after ambiguous broadcast")
	}
	var tx core.Transaction
	var trx core.TransferContract
	if proto.Unmarshal(f.attempts[start], &tx) != nil || len(tx.RawData.Contract) != 1 || tx.RawData.Contract[0].Parameter.UnmarshalTo(&trx) != nil || address.Address(trx.OwnerAddress).String() != q.From || address.Address(trx.ToAddress).String() != vendor || trx.Amount != 1000000 {
		t.Fatal("signed rental was not the single reviewed native transfer")
	}
	s.Close()
	v = run(t, s, Command{Action: "unlock", ID: id, Password: testPassword}).(View)
	waitRoute(t, s.link)
	if v.Rental == nil || v.WaitingRental == nil || v.WaitingRental.Hash != hash {
		t.Fatal("rental did not survive reopening")
	}
	check := scoped("check-rental")
	check.Hash = hash
	finish := scoped("finish-rental")
	finish.Hash = hash
	rejects(t, s, rent)
	native := token
	native.Asset = "native"
	rejects(t, s, native)
	original = run(t, s, token).(Quote)
	rejects(t, s, send(original, testPIN)) // Insufficient energy; the rent is still pending.
	rejects(t, s, finish)
	f.energyLimit = 90000
	if v = run(t, s, check).(View); v.WaitingRental == nil || v.WaitingRental.State != "unknown" {
		t.Fatal("resources alone settled a payment without a receipt")
	}
	f.dropReply = false
	f.energyLimit = 41000
	v = run(t, s, Command{Action: "retry", Network: n.ID, Hash: hash, PIN: testPIN}).(View)
	if v.Transfer.Hash != hash || len(f.attempts) != start+2 || !bytes.Equal(f.attempts[start], f.attempts[start+1]) {
		t.Fatal("retry generated a new payment")
	}
	// The payment node has not finalized the rent yet. Only the available energy matters
	// for the USDT review; raw signed rent and its hash must remain tracked independently.
	v = run(t, s, check).(View)
	if v.WaitingRental == nil || v.WaitingRental.State != "pending" || v.Snapshot.Resources.Energy != 40000 {
		t.Fatal("wrong pending rental or available energy")
	}
	f.energyLimit = 131293 // 130,293 remaining after 1,000 used.
	v = run(t, s, check).(View)
	if v.WaitingRental == nil || v.WaitingRental.State != "pending" || v.Snapshot.Resources.Energy != 130293 {
		t.Fatal("enough energy must not fabricate a rental receipt")
	}
	rejects(t, s, rent)
	preset.Auto = false // Manual rentals get the same signing-time check.
	run(t, s, preset)
	token.Amount = "200"
	token.RentalHash = hash
	original = run(t, s, token).(Quote)
	if original.To != payee || original.Amount != "200" || original.Asset != token.Asset || original.Tron.ShortTRX {
		t.Fatal("wrong refreshed original quote")
	}
	f.energyLimit = 41000
	rejects(t, s, send(original, testPIN))
	f.energyLimit = 131293
	rejects(t, s, send(original, "000000"))
	if len(f.attempts) != start+2 {
		t.Fatal("quoting or rechecking resources broadcast another payment")
	}
	v = run(t, s, send(original, testPIN)).(View)
	if v.Transfer.Asset != token.Asset || v.Transfer.Hash == hash || v.WaitingRental == nil || v.WaitingRental.Hash != hash || len(f.attempts) != start+3 || v.Payments[0].Amount != "200" || v.Payments[0].To != payee {
		t.Fatal("expected a separate, explicitly authorized token transfer and the original rent")
	}
	rejects(t, s, token) // The exception is only for a rent, never for another pending token transfer.
	rejects(t, s, rent)
	s.Close()
	v = run(t, s, Command{Action: "unlock", ID: id, Password: testPassword}).(View)
	waitRoute(t, s.link)
	if v.WaitingRental == nil || v.WaitingRental.Hash != hash || v.WaitingRental.State != "pending" {
		t.Fatal("rent tracking lost after reopening")
	}
	f.holdReceipt = false
	f.energyLimit = 1000 // The token transfer has already consumed the rented energy.
	run(t, s, Command{Action: "sync", Network: n.ID})
	v = run(t, s, Command{Action: "view"}).(View)
	if v.WaitingRental != nil || v.Payments[0].State != "confirmed" || v.Payments[1].Hash != hash || v.Payments[1].State != "confirmed" {
		t.Fatal("a confirmed payment for the submitted transfer remained in resource wait after reclamation")
	}
	f.delegated = 80000000
	if v = run(t, s, check).(View); v.WaitingRental != nil {
		t.Fatal("using the energy before finality left a stale rental wait")
	}
	preset.Auto = false
	run(t, s, preset)
	rent.Energy = 0
	q = run(t, s, rent).(Quote)
	v = run(t, s, send(q, testPIN)).(View)
	check.Hash = v.Transfer.Hash
	finish.Hash = check.Hash
	if v = run(t, s, check).(View); v.WaitingRental == nil {
		t.Fatal("manual rental completed with unchanged capacity")
	}
	// An unrelated rental must not prevent a separately reviewed transfer with Auto off.
	token.RentalHash = ""
	f.balance = 500_000_000
	direct := run(t, s, token).(Quote)
	if direct.Tron.Resources.Energy >= direct.Tron.Energy || direct.Tron.ShortTRX || len(f.attempts) != start+4 {
		t.Fatal("expected a payable direct transfer with an energy shortfall and no new broadcast")
	}
	rejects(t, s, send(direct, "000000"))
	v = run(t, s, send(direct, testPIN)).(View)
	if v.Transfer.Asset != token.Asset || v.Payments[0].To != payee || v.WaitingRental == nil || v.WaitingRental.Hash != check.Hash || len(f.attempts) != start+5 {
		t.Fatal("direct transfer did not remain separate from the old rental")
	}
	if err := proto.Unmarshal(f.attempts[start+4], &tx); err != nil || len(tx.RawData.Contract) != 1 || tx.RawData.Contract[0].Type != core.Transaction_Contract_TriggerSmartContract {
		t.Fatal("direct send must broadcast exactly one token contract call")
	}
	if s.vault.data.Payments[s.waitingRental()].Rental.TransferSubmitted {
		t.Fatal("direct transfer consumed the old rental")
	}
	run(t, s, finish)
	v = run(t, s, scoped("clear-rental")).(View)
	if v.WaitingRental != nil || v.Rental != nil || len(f.attempts) != start+5 {
		t.Fatal("ending the wait or clearing settings made another payment")
	}
}

func TestStandaloneRentalWaitsForAddedCapacity(t *testing.T) {
	p := Entry{Activity: Activity{State: "confirmed", At: 100}, Rental: &rentalWait{DelegatedBefore: 100}}
	p.settleRental(&TronResources{Energy: 40000, EnergyLimit: 40000, At: 200}, 100) // Normal recovery, no extra quota.
	p.settleRental(&TronResources{Energy: 90000, EnergyLimit: 90000, At: 99}, 120)  // A scan from before the rental.
	if p.Rental == nil {
		t.Fatal("an old reading or energy recovery completed a manual rental")
	}
	p.settleRental(&TronResources{Energy: 80000, EnergyLimit: 90000, At: 200}, 120)
	if p.Rental != nil {
		t.Fatal("added capacity did not complete manual rental")
	}
}
