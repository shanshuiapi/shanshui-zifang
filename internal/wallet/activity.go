package wallet

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/fbsobreira/gotron-sdk/pkg/address"
)

var approvalTopic = hex.EncodeToString(crypto.Keccak256([]byte("Approval(address,address,uint256)")))

func activityAssetKey(id string) string {
	if len(id) >= 2 && strings.EqualFold(id[:2], "0x") {
		return strings.ToLower(id)
	}
	return id
}

func activityID(a Activity) string {
	return strings.ToLower(a.Hash) + "/" + activityAssetKey(a.Asset) + "/" + a.Event + "/" + a.Kind
}
func activityContent(a Activity) string {
	addressKey := func(addr string) string {
		if len(addr) >= 2 && strings.EqualFold(addr[:2], "0x") {
			return strings.ToLower(addr)
		}
		return addr
	}
	a.Event = ""
	return strings.Join([]string{activityID(a), addressKey(a.From), addressKey(a.To), a.Amount}, "/")
}

func compareActivities(a, b Activity) int {
	if a.At != b.At {
		return cmp.Compare(b.At, a.At)
	}
	if result := strings.Compare(activityID(a), activityID(b)); result != 0 {
		return result
	}
	return strings.Compare(activityContent(a), activityContent(b))
}

// The live cursor advances only over completely read finalized ranges. A newly
// tracked asset starts at that same frontier; its earlier rows belong to the
// silent archive, even if other assets completed their archive long ago.
func (c node) scanHistory(ctx context.Context, owner string, snap *Snapshot, observed ...*int64) ([]Activity, bool, error) {
	window, step := c.historyLimits()
	head, tip, err := c.historyTip(ctx)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if head <= 0 || head < snap.Through {
		return nil, false, errors.New("确认高度无效或索引仍在追赶上次同步高度")
	}
	if err := c.verifyMonitorCursor(ctx, snap.MonitorBlock); err != nil {
		return nil, false, err
	}
	if len(observed) > 0 && observed[0] != nil {
		*observed[0] = head
	}
	next := *snap
	next.KeepHistory = true
	next.Quiet = maps.Clone(snap.Quiet)
	if next.Quiet == nil {
		next.Quiet = make(map[string]int64)
	}
	from := snap.Through + 1
	if snap.Through == 0 && snap.TronForward == nil {
		if snap.HistoryAnchor > head {
			return nil, false, errors.New("索引尚未到达历史扫描的确认起点")
		}
		if snap.HistoryAnchor > 0 {
			// The archive owns every range through its durable anchor, even
			// when the first live read starts after a restart.
			from = snap.HistoryAnchor + 1
		} else {
			from = max(int64(1), head-window+1)
		}
	}
	next.prepareHistory(c.Network, from, head)
	for _, a := range c.Assets {
		if _, known := next.Quiet[a.key()]; !known {
			next.Quiet[a.key()] = head
		}
	}
	end := from - 1
	var fresh []Activity
	if from <= head {
		end = from + min(head-from, step-1)
		var rows []Activity
		if c.Tron {
			rows, end, err = c.tronHistoryPage(ctx, owner, from, end, &next, false)
		} else {
			for {
				rows, err = c.historyRange(ctx, owner, from, end)
				smaller, limited := reducedLogSpan(ctx, err, end-from+1, step)
				if !limited {
					break
				}
				end = from + smaller - 1
			}
		}
		if err != nil {
			return nil, false, err
		}
		if len(rows) > 0 {
			var added []Activity
			next.History, added = mergeHistory(snap.History, rows)
			for _, r := range added {
				if r.Height > next.Quiet[r.Asset] && r.State == "confirmed" {
					fresh = append(fresh, r)
				}
			}
		}
	}
	checkpoint, err := c.monitorCheckpoint(ctx, snap.MonitorBlock, end, tip)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	next.MonitorBlock, next.Through = checkpoint, end
	next.summarizeHistory()
	next.HistoryAt = max(nowMS(), snap.HistoryAt+1)
	*snap = next
	return fresh, end < head, nil
}

// Match old cache entries without event indices by content. One legacy entry
// can account for at most one of several identical logs in a single transaction.
func mergeHistory(previous, rows []Activity) (merged, additions []Activity) {
	// An empty event is the primary native transfer, but for old token rows
	// it means the cache predates log indices. Only the latter need matching.
	indexed, legacy := map[string]Activity{}, map[string]Activity{}
	knownIDs, knownLegacy := map[string]bool{}, map[string]bool{}
	for i, list := range [][]Activity{previous, rows} {
		for _, r := range list {
			if r.Asset != "native" && r.Event == "" {
				content := activityContent(r)
				legacy[content] = r
				if i == 0 {
					knownLegacy[content] = true
				}
				continue
			}
			id := activityID(r)
			indexed[id] = r
			if i == 0 {
				knownIDs[id] = true
			}
		}
	}
	merged = make([]Activity, 0, len(indexed)+len(legacy))
	for _, r := range indexed {
		if len(legacy) > 0 {
			delete(legacy, activityContent(r))
		}
		merged = append(merged, r)
	}
	for _, r := range legacy {
		merged = append(merged, r)
	}
	slices.SortFunc(merged, compareActivities)
	for _, r := range merged {
		if knownIDs[activityID(r)] {
			continue
		}
		if len(knownLegacy) > 0 {
			content := activityContent(r)
			if knownLegacy[content] {
				delete(knownLegacy, content)
				continue
			}
		}
		additions = append(additions, r)
	}
	return merged, additions
}

// A Transfer or Approval from a tracked fungible token can be discarded only
// when its decoded addresses prove that it belongs to a different account.
// Malformed matching events must leave the interval open for retry.
func (n Network) trackedEVMEvent(owner, contract string, topics []string, data string) (bool, error) {
	if !common.IsHexAddress(contract) {
		return false, errors.New("代币日志缺少有效合约地址")
	}
	if _, err := n.asset(activityAssetKey(contract)); err != nil {
		return false, nil
	}
	if len(topics) == 0 {
		return false, errors.New("代币日志缺少事件类型")
	}
	kind := strings.TrimPrefix(strings.ToLower(topics[0]), "0x")
	if kind != transferTopic && kind != approvalTopic {
		return false, nil
	}
	if len(topics) != 3 {
		return false, errors.New("代币日志的索引地址数量无效")
	}
	addresses := [2]string{}
	for i, topic := range topics[1:] {
		topic = strings.TrimPrefix(strings.ToLower(topic), "0x")
		if len(topic) != 64 || !strings.HasPrefix(topic, "000000000000000000000000") || !common.IsHexAddress(topic[24:]) {
			return false, errors.New("代币日志含无效的索引地址")
		}
		addresses[i] = "0x" + topic[24:]
	}
	if !strings.EqualFold(addresses[0], owner) && (kind == approvalTopic || !strings.EqualFold(addresses[1], owner)) {
		return false, nil
	}
	if !validBlockHash(strings.ToLower(data)) {
		return false, errors.New("代币日志缺少完整的转账或授权金额")
	}
	return true, nil
}

func decodedEvent(n Network, owner, hash string, at, height int64, index int, contract string, topics []string, data string) (Activity, bool) {
	if len(topics) != 3 {
		return Activity{}, false
	}
	stripPrefix := func(s string) string {
		if len(s) >= 2 && strings.EqualFold(s[:2], "0x") {
			return s[2:]
		}
		return s
	}
	topic := strings.ToLower(stripPrefix(topics[0]))
	if topic != transferTopic && topic != approvalTopic {
		return Activity{}, false
	}
	asAddress := func(s string) string {
		raw, err := hex.DecodeString(stripPrefix(s))
		if err != nil || len(raw) != 32 {
			return ""
		}
		if n.Tron {
			return address.Address(append([]byte{0x41}, raw[12:]...)).String()
		}
		return common.BytesToAddress(raw[12:]).Hex()
	}
	from, to := asAddress(topics[1]), asAddress(topics[2])
	isOwner := func(addr string) bool {
		if n.Tron {
			return addr == owner
		}
		return strings.EqualFold(addr, owner)
	}
	if from == "" || to == "" || !isOwner(from) && (topic == approvalTopic || !isOwner(to)) {
		return Activity{}, false
	}
	if !n.Tron {
		contract = strings.ToLower(contract)
	}
	a, err := n.asset((Asset{Contract: contract}).key())
	if err != nil || a.Contract == "" {
		return Activity{}, false
	}
	raw, err := hex.DecodeString(stripPrefix(data))
	if err != nil || len(raw) != 32 {
		return Activity{}, false
	}
	kind := ""
	if topic == approvalTopic {
		kind = "approval"
	}
	return Activity{Hash: hash, From: from, To: to, Asset: a.key(), Amount: display(new(big.Int).SetBytes(raw), a.Decimals), State: "confirmed", At: at, Height: height, Event: strconv.Itoa(index), Kind: kind}, true
}
