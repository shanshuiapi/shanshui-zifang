package wallet

import (
	"crypto/ecdsa"
	"errors"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Keyed like the rest of the encrypted account journal. Each command edits one
// network of the active account. Never accept journal keys from the caller.
type QuickSettings map[string]QuickProfile

type QuickContact struct {
	Name, Address string
	Trusted       bool
}

type QuickLimits struct {
	Single, Total, MaxFee     string
	TrustedOnly, AllowRental  bool
	RentalSingle, RentalTotal string
}

type QuickProfile struct {
	Contacts []QuickContact
	Limits   QuickLimits
	Revision uint32
}

type QuickView struct {
	QuickProfile
	Supported, Active                bool
	Used, Remaining, RemainingRental string
}

// The signing key exists only in this unlocked session. The daily amounts
// belong to the encrypted account journal and survive a new authorization.
type quickAuthorization struct {
	epoch                      uint64
	wallet, scope, from, route string
	revision                   uint32
	key                        *ecdsa.PrivateKey
	single, daily, maxFee      *big.Int
	rentalSingle, rentalDaily  *big.Int
	provider, providerAmount   string
}

func quickToken(n Network) (Asset, bool) {
	switch {
	case n.ID == "bsc" && n.ChainID == 56 && !n.Tron && !n.Test:
		return bscUSDT, true
	case n.ID == "tron" && n.ChainID == 728126428 && n.Tron && !n.Test:
		return tronUSDT, true
	default:
		return Asset{}, false
	}
}

func (s *Session) quickProfile() QuickProfile {
	data := &s.vault.data
	if p, ok := data.Quick[data.cacheKey(s.network.ID)]; ok {
		return p
	}
	limits := QuickLimits{Single: "10", Total: "50", TrustedOnly: true, MaxFee: "0.001"}
	if s.network.Tron {
		limits.MaxFee = "20"
		limits.RentalSingle = "4"
		limits.RentalTotal = "20"
	}
	return QuickProfile{Limits: limits}
}

func (s *Session) revokeQuick() {
	a := s.quick
	if a == nil {
		return
	}
	s.quick = nil
	wipeKey(a.key)
}

func (s *Session) quickActive() bool {
	a := s.quick
	if a == nil {
		return false
	}
	v := s.vault
	if a.epoch != paymentEpoch.Load() || v.journal == nil || v.account.ID != a.wallet || a.scope != v.data.cacheKey(s.network.ID) ||
		v.addresses.forNetwork(s.network) != a.from || v.data.RouteID != a.route ||
		s.quickProfile().Revision != a.revision || v.data.PIN.Failures >= pinLimit {
		s.revokeQuick()
		return false
	}
	return true
}

func (s *Session) quickView() QuickView {
	asset, supported := quickToken(s.network)
	out := QuickView{QuickProfile: s.quickProfile(), Supported: supported}
	out.Contacts = slices.Clone(out.Contacts)
	if !supported {
		return out
	}
	out.Active = s.quickActive()
	usage, ok := s.vault.data.dailyUsage(s.network.ID, time.Now())
	if !ok {
		out.Remaining = "0"
		return out
	}
	out.Used = display(usage.USDT, asset.Decimals)
	if daily, err := parseAmount(out.Limits.Total, asset.Decimals); err == nil {
		out.Remaining = display(remainingQuick(daily, usage.USDT), asset.Decimals)
	}
	if out.Limits.AllowRental {
		if daily, err := parseAmount(out.Limits.RentalTotal, 6); err == nil {
			out.RemainingRental = display(remainingQuick(daily, usage.Rental), 6)
		}
	}
	return out
}

func trustedContacts(contacts []QuickContact) map[string]string {
	trusted := map[string]string{}
	for _, row := range contacts {
		if row.Trusted {
			trusted[row.Address] = row.Name
		}
	}
	return trusted
}

func normalizedContacts(entries []QuickContact, network Network) ([]QuickContact, error) {
	contacts := slices.Clone(entries)
	seen := make(map[string]bool, len(contacts))
	for i := range contacts {
		row := &contacts[i]
		row.Name = strings.TrimSpace(row.Name)
		if row.Name == "" || utf8.RuneCountInString(row.Name) > 48 || strings.IndexFunc(row.Name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
			return nil, errors.New("收款人备注需为 1 至 48 个可见字符")
		}
		address, _, err := recipient(row.Address, network.Tron)
		if err != nil {
			return nil, err
		}
		if seen[address] {
			return nil, errors.New("该地址已在当前地址簿中")
		}
		seen[address] = true
		row.Address = address
	}
	return contacts, nil
}

func (s *Session) quickLimits(limits QuickLimits) (*quickAuthorization, error) {
	token, ok := quickToken(s.network)
	if !ok {
		return nil, errors.New("小额免密仅支持 BSC 和波场主网的内置 USDT")
	}
	single, err := parseAmount(limits.Single, token.Decimals)
	if err != nil {
		return nil, errors.New("单笔免密额度无效")
	}
	total, err := parseAmount(limits.Total, token.Decimals)
	if err != nil || total.Cmp(single) < 0 {
		return nil, errors.New("每日免密上限不能低于单笔免密上限")
	}
	fee, err := parseAmount(limits.MaxFee, s.network.native().Decimals)
	if err != nil {
		return nil, errors.New("单笔手续费上限无效")
	}
	a := &quickAuthorization{single: single, daily: total, maxFee: fee}
	if limits.AllowRental {
		if !s.network.Tron {
			return nil, errors.New("仅波场网络支持配套能量租赁")
		}
		a.rentalSingle, err = parseAmount(limits.RentalSingle, 6)
		if err != nil || !a.rentalSingle.IsInt64() {
			return nil, errors.New("单次租金上限无效")
		}
		a.rentalDaily, err = parseAmount(limits.RentalTotal, 6)
		if err != nil || a.rentalDaily.Cmp(a.rentalSingle) < 0 {
			return nil, errors.New("每日租金上限不能低于单次租金上限")
		}
	}
	return a, nil
}

func (s *Session) quickCommand(q Command) (View, error) {
	v := s.vault
	if v.journal == nil || q.ID != v.account.ID || q.Number != v.data.Active+1 || q.Network != s.network.ID {
		return View{}, errors.New("钱包、账户或网络已切换，请重新打开支付设置")
	}
	if q.Action == "quick-disable" {
		s.clearSingleUse()
		return s.view()
	}
	enable := q.Action == "quick-enable"
	if (!enable && q.Action != "quick-save") || q.Quick == nil || len(*q.Quick) != 1 {
		return View{}, errors.New("请重新核对支付设置")
	}
	previous := s.quickProfile()
	profile, ok := (*q.Quick)[q.Network]
	if !ok || profile.Revision != previous.Revision {
		return View{}, errors.New("支付设置已更改，请重新打开")
	}
	contacts, err := normalizedContacts(profile.Contacts, s.network)
	if err != nil {
		return View{}, err
	}
	profile.Contacts = contacts
	trusted := trustedContacts(contacts)
	limitsChanged := profile.Limits != previous.Limits
	needPIN := enable || limitsChanged || !maps.Equal(trusted, trustedContacts(previous.Contacts))
	var auth *quickAuthorization
	if enable || limitsChanged {
		auth, err = s.quickLimits(profile.Limits)
		if err != nil {
			return View{}, err
		}
	}
	if enable {
		if q.epoch != paymentEpoch.Load() {
			return View{}, errPaymentInvalidated
		}
		auth.epoch = q.epoch
		if profile.Limits.TrustedOnly && len(trusted) == 0 {
			return View{}, errors.New("请先在地址簿中指定允许免密的收款地址")
		}
		if profile.Limits.AllowRental {
			preset := s.rentalPreset()
			if preset == nil || preset.Address != q.To || preset.Amount != q.Amount {
				return View{}, errors.New("租赁服务或租金已变化，请重新核对")
			}
			rent, err := parseAmount(preset.Amount, 6)
			if err != nil || rent.Cmp(auth.rentalSingle) > 0 {
				return View{}, errors.New("当前租金超出单次租金上限")
			}
			auth.provider, auth.providerAmount = preset.Address, preset.Amount
		}
	}
	if needPIN {
		seed, err := s.paymentSeed(q.PIN)
		if err != nil {
			return View{}, err
		}
		if enable {
			auth.key, err = deriveKey(seed, s.network.Tron, v.data.Active)
		}
		clear(seed)
		if err != nil {
			return View{}, err
		}
	}
	if limitsChanged || !slices.Equal(contacts, previous.Contacts) {
		profile.Revision++
		if err = v.change(func(data *accountState) {
			profiles := maps.Clone(data.Quick)
			if profiles == nil {
				profiles = QuickSettings{}
			}
			profiles[data.cacheKey(q.Network)] = profile
			data.Quick = profiles
		}); err != nil {
			if enable {
				wipeKey(auth.key)
			}
			return View{}, err
		}
	}
	s.clearSingleUse()
	if enable {
		if auth.epoch != paymentEpoch.Load() {
			wipeKey(auth.key)
			return View{}, errPaymentInvalidated
		}
		auth.wallet, auth.scope, auth.revision = v.account.ID, v.data.cacheKey(q.Network), profile.Revision
		auth.from, auth.route = v.addresses.forNetwork(s.network), v.data.RouteID
		s.quick = auth
	}
	return s.view()
}
