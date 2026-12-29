// Package wallet implements locally signed transfers over an explicitly supplied route.
package wallet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
)

type Asset struct {
	Symbol       string
	Decimals     int
	Contract     string
	Name, Source string
}
type Network struct {
	ID, Name, Native string
	ChainID          int64
	Tron, Test       bool
	Assets           []Asset
	rpc, indexer     string
	api              apiEndpoints
	requests         *apiScheduler
	usage            *apiUsage
	receipts         *receiptGroup
	quotaRoute       uint64
}

func (a Asset) key() string {
	if a.Contract == "" {
		return "native"
	}
	if strings.HasPrefix(a.Contract, "0x") {
		return strings.ToLower(a.Contract)
	}
	return a.Contract
}
func (n Network) asset(id string) (Asset, error) {
	for _, a := range n.Assets {
		if a.key() == id {
			return a, nil
		}
	}
	return Asset{}, errors.New("当前网络没有这项资产")
}
func (n Network) native() Asset { return n.Assets[0] }
func (n Network) historyWindow() int64 {
	switch n.ID {
	case "base":
		return 10000
	case "bsc", "polygon":
		return 1000
	}
	return 0
}
func (n Network) isBase() bool { return n.ChainID == 8453 || n.ChainID == 84532 }

func parseAmount(s string, decimals int) (*big.Int, error) {
	bad := errors.New("金额必须大于零，且不能超过资产精度")
	whole, fraction, dot := strings.Cut(strings.TrimSpace(s), ".")
	if len(whole) == 0 || len(whole) > 78 || len(fraction) > decimals || dot && len(fraction) == 0 {
		return nil, bad
	}
	digits := whole + fraction
	for _, c := range digits {
		if c < '0' || c > '9' {
			return nil, bad
		}
	}
	v, ok := new(big.Int).SetString(digits+strings.Repeat("0", decimals-len(fraction)), 10)
	if !ok || v.Sign() <= 0 || v.BitLen() > 256 {
		return nil, bad
	}
	return v, nil
}
func display(v *big.Int, decimals int) string {
	s := v.String()
	if decimals == 0 {
		return s
	}
	if len(s) <= decimals {
		s = strings.Repeat("0", decimals+1-len(s)) + s
	}
	i := len(s) - decimals
	return strings.TrimRight(strings.TrimRight(s[:i]+"."+s[i:], "0"), ".")
}
func recipient(s string, tron bool) (string, []byte, error) {
	s = strings.TrimSpace(s)
	bad := errors.New("收款地址与当前网络不匹配，或校验失败")
	if tron {
		a, err := address.Base58ToAddress(s)
		if err != nil || len(a) != 21 || a[0] != 0x41 || bytes.Equal(a[1:], make([]byte, 20)) || a.String() != s {
			return "", nil, bad
		}
		return s, a[1:], nil
	}
	if !strings.HasPrefix(s, "0x") || len(s) != 42 || !common.IsHexAddress(s) {
		return "", nil, bad
	}
	a := common.HexToAddress(s)
	body := s[2:]
	if a == (common.Address{}) || body != strings.ToLower(body) && body != strings.ToUpper(body) && a.Hex() != s {
		return "", nil, bad
	}
	return a.Hex(), a.Bytes(), nil
}
func abiCall(selector string, args ...[]byte) []byte {
	head, _ := hex.DecodeString(selector)
	for _, arg := range args {
		head = append(head, common.LeftPadBytes(arg, 32)...)
	}
	return head
}

type Balance struct {
	Value string
	At    int64
}
type Activity struct {
	Hash, From, To, Amount, Asset, State string
	At                                   int64
	Height                               int64  `json:",omitempty"`
	Event, Kind                          string `json:",omitempty"`
}
type Entry struct {
	BatchResources *TronPaymentResources `json:",omitempty"`
	BatchFee       string                `json:",omitempty"` // Settled TRON network fee in TRX. Empty means unverified.
	Distribution   *Distribution         `json:",omitempty"`
	TaskID         string                `json:",omitempty"`
	Activity
	Network      string
	AccountIndex uint32      `json:",omitempty"`
	Raw          []byte      `json:",omitempty"`
	Rental       *rentalWait `json:",omitempty"`
	Nonce        uint64
	Expires      int64
}
type Snapshot struct {
	MonitorCheckedAt int64            `json:",omitempty"`
	ArchiveCheckedAt int64            `json:",omitempty"`
	ArchiveFirst     *ArchiveBoundary `json:",omitempty"`
	Balances         map[string]Balance
	History          []Activity
	HistoryAt        int64
	HistoryRevision  uint64 // Changes to transaction rows, independent of scanner progress.
	Through          int64
	MonitorBlock     *BlockCheckpoint `json:",omitempty"`
	IncomingBlock    *BlockCheckpoint `json:",omitempty"`
	// HistoryStart and Through bound the continuously scanned range for tracked
	// assets. EVM uses block numbers, TRON uses confirmed block timestamps.
	HistoryStart    int64 `json:",omitempty"`
	HistoryComplete bool  `json:",omitempty"`
	// The anchor does not move as live monitoring catches up. Per-asset
	// boundaries let a newly tracked token backfill without rereading others.
	HistoryAnchor     int64            `json:",omitempty"`
	HistoryStarts     map[string]int64 `json:",omitempty"`
	HistoryPrefixes   map[string]int64 `json:",omitempty"`
	HistoryNativePage string           `json:",omitempty"`
	HistoryGeneration uint64           `json:",omitempty"`
	HistorySpan       int64            `json:",omitempty"`
	TronForward       *tronReceiptPage `json:",omitempty"`
	TronReverse       *tronReceiptPage `json:",omitempty"`
	HistoryTotal      int              `json:",omitempty"`
	HistoryHasMore    bool             `json:",omitempty"`
	// Independent, inclusive coverage of finalized stablecoin deposits by recipient.
	IncomingAnchor  int64 `json:",omitempty"`
	IncomingStart   int64 `json:",omitempty"`
	IncomingThrough int64 `json:",omitempty"`
	// Finalized blocks scanned from genesis while the two ranges are disjoint.
	IncomingArchiveThrough int64 `json:",omitempty"`
	IncomingArchiveSpan    int64 `json:",omitempty"`
	// One-time review of old BSC live pages. The inclusive end is fixed at upgrade.
	BSCReviewFrom int64 `json:",omitempty"`
	BSCReviewEnd  int64 `json:",omitempty"`
	// An address index supplies candidates page by page. Only checked log ranges
	// move the coverage bounds, even when the index returns no transactions.
	IncomingIndexRead    bool   `json:",omitempty"`
	IncomingIndexCursor  string `json:",omitempty"`
	IncomingIndexRetryAt int64  `json:",omitempty"`
	// Confirmed height-zero timestamp on TRON, or -1 if the node omitted it.
	HistoryFloor int64 `json:",omitempty"`
	// Older wallet versions use this flag to retain the full local history.
	KeepHistory bool             `json:",omitempty"`
	Quiet       map[string]int64 `json:",omitempty"`
	Activated   *bool            `json:",omitempty"`
	Resources   *TronResources   `json:",omitempty"`
}
type Intent struct{ Network, Asset, From, To, Amount string }
type Quote struct {
	QuickAllowed   bool   `json:",omitempty"`
	QuickReason    string `json:",omitempty"`
	LinkedTransfer *Quote `json:",omitempty"`
	Authorized     bool   `json:",omitempty"`
	FeeCeiling     string `json:",omitempty"`
	Intent
	ID, Fee, FeeDetail string
	Tron               *TronEstimate `json:",omitempty"`
	Expires            int64
}
type draft struct {
	quickDebit *quickUsage // Prepared only by the signer for this payment.
	linked     *draft
	Quote
	unsigned   []byte
	nonce      uint64
	txExpires  int64
	rental     *rentalWait
	rentalHash string // Rent explicitly selected for this token quote.

	rentalInputs *pairedRentalInputs // One-use, local to this quote. Never serialized.
}

func nowMS() int64 { return time.Now().UnixMilli() }
