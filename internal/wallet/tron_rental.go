package wallet

import (
	"context"
	"errors"
	"slices"
	"time"
)

type RentalPreset struct {
	Tiers           []RentalTier `json:",omitempty"`
	Address, Amount string
	Auto            bool
}

// A pending rental is stored on the actual signed TRX payment, before broadcast.
type rentalWait struct {
	DelegatedBefore, Required int64
	TransferSubmitted         bool `json:",omitempty"` // The reviewed token transfer was signed with sufficient energy.
}

// An automatic transfer immediately asks for the paired rent. Share only
// that planning pass, never a user choice, a retry or a different endpoint.
type pairedRentalInputs struct {
	source node
	*tronQuoteInputs
}

func (in *tronQuoteInputs) freshForRental() bool {
	age := nowMS() - in.at
	return age >= 0 && age < (10*time.Second).Milliseconds()
}

func (d *draft) takeRentalInputs(c node) *tronQuoteInputs {
	shared := d.rentalInputs
	d.rentalInputs = nil
	if shared == nil {
		return nil
	}
	previous := shared.source
	if previous.http != c.http || previous.quotaRoute != c.quotaRoute || previous.ID != c.ID || previous.ChainID != c.ChainID ||
		previous.rpc != c.rpc || previous.indexer != c.indexer || previous.api != c.api {
		return nil
	}
	if !shared.freshForRental() || shared.payer.Address != d.From {
		return nil
	}
	return shared.tronQuoteInputs
}

func (s *Session) rentalPreset() *RentalPreset {
	d := s.vault.data
	if p, ok := d.Rentals[d.cacheKey(s.network.ID)]; ok {
		return &p
	}
	return nil
}

func (t *BatchTask) matchesRentalPreset(p *RentalPreset) bool {
	return p != nil && slices.Equal(p.Tiers, t.Tiers) &&
		(len(t.Tiers) > 0 || p.Address == t.RentalAddress && p.Amount == t.RentalAmount)
}

// A prior version allowed changing the preset after paying rent. Restore
// just the reviewed terms required to resume that lease without paying again.
func (s *Session) batchRentalRestore(t *BatchTask) *RentalPreset {
	if t.AccountIndex != s.vault.data.Active || t.Mode != "rent" || t.PendingHash != "" || s.hasBatch(t.AccountIndex, t.Network) {
		return nil
	}
	// On reopen an orphaned running or queued grant is presented as paused.
	if (t.State != "paused" && t.State != "running" && t.State != "queued") || !t.hasPaidLease() {
		return nil
	}
	current := s.rentalPreset()
	if t.matchesRentalPreset(current) {
		return nil
	}
	var p RentalPreset
	if current != nil {
		p = *current
	}
	p.Tiers = slices.Clone(t.Tiers)
	if len(t.Tiers) == 0 {
		p.Address, p.Amount = t.RentalAddress, t.RentalAmount
	} else if current == nil {
		// Tiered tasks store a maximum price in RentalAmount. Keep the
		// current fixed preset or use one whole reviewed tier if cleared.
		p.Address, p.Amount = t.Tiers[0].Address, t.Tiers[0].Amount
	}
	if p.Address == "" || p.Amount == "" {
		return nil
	}
	return &p
}

func (s *Session) canRestoreBatchRental(t *BatchTask, q Command) bool {
	if q.Action != "set-rental" {
		return false
	}
	p := s.batchRentalRestore(t)
	return p != nil && q.To == p.Address && q.Amount == p.Amount && q.Auto == p.Auto && slices.Equal(q.Tiers, p.Tiers)
}

func (s *Session) waitingRental() int {
	d := s.vault.data
	for i := len(d.Payments) - 1; i >= 0; i-- {
		p := &d.Payments[i]
		if p.Network == s.network.ID && p.AccountIndex == d.Active && p.Rental != nil {
			return i
		}
	}
	return -1
}
func (s *Session) setRental(q Command) (View, error) {
	var preset RentalPreset
	if q.Action != "clear-rental" {
		addr, _, err := recipient(q.To, true)
		if err != nil {
			return View{}, err
		}
		if addr == s.vault.addresses.TRON {
			return View{}, errors.New("租金收款地址不能是当前付款地址")
		}
		sun, err := parseAmount(q.Amount, 6)
		if err != nil {
			return View{}, err
		}
		if !sun.IsInt64() {
			return View{}, errors.New("租金超出 TRX 金额范围")
		}
		tiers, err := normalizeRentalTiers(q.Tiers, s.vault.addresses.TRON)
		if err != nil {
			return View{}, err
		}
		preset = RentalPreset{Address: addr, Amount: display(sun, 6), Auto: q.Auto, Tiers: tiers}
	}
	if err := s.vault.change(func(d *accountState) {
		k := d.cacheKey(q.Network)
		if preset.Address == "" {
			delete(d.Rentals, k)
			return
		}
		if d.Rentals == nil {
			d.Rentals = map[string]RentalPreset{}
		}
		d.Rentals[k] = preset
	}); err != nil {
		return View{}, err
	}
	s.draft = nil
	return s.view()
}
func (s *Session) quoteRental(ctx context.Context, c node, q Command) (Quote, error) {
	original := s.draft
	if original != nil && original.linked != nil {
		original = original.linked
	}
	s.draft = nil
	if q.QuoteID != "" && (original == nil || original.ID != q.QuoteID || s.draftEpoch != q.epoch || original.Expires <= nowMS() ||
		original.Network != c.ID || original.From != s.vault.addresses.TRON || original.Asset != tronUSDT.key() || original.Tron == nil || original.Tron.Energy != q.Energy || original.rentalHash != "") {
		return Quote{}, errors.New("原转账已变化，请返回重新估算")
	}
	p := s.rentalPreset()
	if p == nil {
		return Quote{}, errors.New("请先设置租金收款地址和每次金额")
	}
	if s.waitingRental() >= 0 {
		return Quote{}, errors.New("已有租金付款，请查看原交易并检查能量")
	}
	if q.Energy < 0 {
		return Quote{}, errors.New("所需能量无效")
	}
	var inputs *tronQuoteInputs
	if q.QuoteID != "" && p.Auto {
		inputs = original.takeRentalInputs(c)
	}
	rent := Command{epoch: q.epoch, Asset: "native", To: p.Address, Amount: p.Amount}
	quote, err := s.prepare(ctx, c, rent, inputs)
	// The provider account lookup can outlive the shared inputs. Discard
	// that draft before exposing it, and quote normally on the same node.
	if err == nil && inputs != nil && !inputs.freshForRental() && original.Expires > nowMS() {
		quote, err = s.prepare(ctx, c, rent, nil)
	}
	if err != nil {
		// A transient node error must not strand the retry button. Keep only
		// the original token quote, never a previously prepared rent payment.
		if q.QuoteID != "" && original.Expires > nowMS() && q.epoch == paymentEpoch.Load() {
			s.draft = original
		}
		return Quote{}, err
	}
	if q.QuoteID != "" && original.Expires <= nowMS() {
		s.draft = nil
		return Quote{}, errors.New("原转账报价已过期，请重新估算")
	}
	res := quote.Tron.Resources
	if q.Energy > 0 && res.Energy >= q.Energy {
		s.draft = nil
		return Quote{}, errors.New("当前能量已足够，请返回转账重新估算")
	}
	s.draft.rental = &rentalWait{Required: q.Energy}
	if q.QuoteID != "" {
		s.draft.Expires = min(s.draft.Expires, original.Expires)
		// Refresh the original decision without mutating earlier quote responses.
		linked := *original
		s.quickQuote(&linked)
		s.draft.linked = &linked
		s.draft.LinkedTransfer = &linked.Quote
	}
	s.quickQuote(s.draft)
	return s.draft.Quote, nil
}
func (s *Session) checkRentalBeforeSigning(ctx context.Context, c node, d *draft) error {
	if d.Tron.ShortTRX {
		return errors.New("TRX 不足以支付当前转账费用，请先租用能量并重新估算")
	}
	if d.rental != nil {
		if d.rental.Required > 0 {
			r, err := c.tronResources(ctx, d.From)
			if err != nil {
				return err
			}
			if r.Energy >= d.rental.Required {
				return errors.New("当前能量已足够，请返回转账重新估算")
			}
		}
		owner, err := c.account(ctx, d.From)
		if err != nil {
			return err
		}
		if owner.Address != d.From {
			return errors.New("节点未能核实租金付款账户，请重新估算")
		}
		rent, err := parseAmount(d.Amount, 6)
		if err != nil || !rent.IsInt64() || owner.Balance < rent.Int64() {
			return errors.New("TRX 余额不足以支付租金，请重新估算")
		}
		d.rental.DelegatedBefore = owner.receivedEnergyStake()
	} else if p := s.rentalPreset(); d.Tron.Energy > 0 && (d.rentalHash != "" || (p != nil && p.Auto)) {
		r, err := c.tronResources(ctx, d.From)
		if err != nil {
			return err
		}
		if r.Energy < d.Tron.Energy {
			return errors.New("可用能量不足，请重新估算转账费用")
		}
	}
	return nil
}
func (p *Entry) hasRentalEnergy(res *TronResources) bool {
	return p.Rental != nil && res != nil && res.At >= p.At && res.Energy >= max(1, p.Rental.Required)
}

func (p *Entry) settleRental(res *TronResources, delegated int64) {
	if p.Rental == nil {
		return
	}
	switch p.State {
	case "confirmed":
		// Available energy can recover on its own. Also observe additional inbound stake.
		// The provider may already have reclaimed the energy used by the linked transfer.
		if p.Rental.TransferSubmitted || (p.hasRentalEnergy(res) && delegated > p.Rental.DelegatedBefore) {
			p.Rental = nil
		}
	case "failed", "expired", "replaced":
		p.Rental = nil
	case "unverified":
		// Keep the original order until checkRental resolves the conflicting receipt.
		return
	}
}
func (s *Session) checkRental(ctx context.Context, c node, hash string) (View, error) {
	i := s.waitingRental()
	if i < 0 {
		return s.view()
	}
	before := s.vault.data.Payments[i]
	p := before
	if p.Hash != hash {
		return View{}, errors.New("租金交易已切换")
	}
	if err := c.verify(ctx); err != nil {
		return View{}, err
	}
	if p.State != "confirmed" {
		state, err := c.receipt(ctx, &p)
		if err != nil {
			return View{}, err
		}
		if state != "unknown" {
			updatePayment(&p, state)
		}
	}
	res, err := c.tronResources(ctx, p.From)
	if err != nil {
		return View{}, err
	}
	var delegated int64
	if p.State == "confirmed" && !p.Rental.TransferSubmitted && p.hasRentalEnergy(&res) {
		owner, err := c.account(ctx, p.From)
		if err != nil {
			return View{}, err
		}
		delegated = owner.receivedEnergyStake()
	}
	p.settleRental(&res, delegated)
	// A waiting dialog polls the node; only rewrite the encrypted wallet when something changed.
	cache := s.vault.data.Cache[s.vault.data.cacheKey(c.ID)].Resources
	if cache != nil && before.State == p.State && before.Rental == p.Rental {
		observed := res
		observed.At = cache.At
		if observed == *cache {
			return s.view()
		}
	}
	err = s.vault.change(func(d *accountState) {
		d.Payments[i] = p
		k := d.cacheKey(c.ID)
		snap := d.Cache[k]
		snap.Resources = &res
		d.Cache[k] = snap
	})
	if err != nil {
		return View{}, err
	}
	return s.view()
}
func (s *Session) finishRental(hash string) (View, error) {
	s.clearPaired()
	i := s.waitingRental()
	if i < 0 {
		return s.view()
	}
	p := s.vault.data.Payments[i]
	if p.Hash != hash || p.State != "confirmed" {
		return View{}, errors.New("请先确认原租金交易的链上结果")
	}
	if err := s.vault.change(func(d *accountState) { d.Payments[i].Rental = nil }); err != nil {
		return View{}, err
	}
	return s.view()
}
