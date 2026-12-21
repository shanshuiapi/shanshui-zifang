package wallet

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	"google.golang.org/protobuf/proto"
)

func TestBatchAPIIndexerOnlyChange(t *testing.T) {
	s := NewSession("", nil)
	n := s.configuredNetwork(networks[2], walletAPIConfig{Provider: customProvider, RPC: "https://rpc.invalid", IndexerURL: "https://old.invalid"})
	r := &batchRun{id: "task", node: node{Network: n}}
	s.runs = map[string]*batchRun{r.id: r}
	n.indexer = "https://new.invalid"
	s.updateBatchAPI(n)
	// Without a grant the worker stops immediately after selecting the node.
	if delay, err := s.batchTick(t.Context(), r); err != nil || delay >= 0 || r.node.indexer != n.indexer {
		t.Fatal("batch kept the previous account index after an index-only change")
	}
}

func (l *tronTestLedger) testBatchAPIFallback(t *testing.T, connect Connect, to string) {
	s, preset := l.session(t, connect, networks[2])
	fixture := s.client.Transport
	var steps []string
	s.client.Transport = testAPITransport(func(req *http.Request) (*http.Response, error) {
		// Preserve the original HTTPS origin for scheduling and cooldown. Only
		// the cloned request reaches the route's local fixture.
		if req.URL.Scheme != "https" {
			return nil, errors.New("expected HTTPS API")
		}
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host, local.Host = "http", "rpc.wallet.invalid", "rpc.wallet.invalid"
		if req.URL.Host == "tron-evm-rpc.publicnode.com" {
			local.URL.Path = "/jsonrpc"
		}
		if local.URL.Path == "/jsonrpc" {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			var call struct{ Method string }
			if json.NewDecoder(body).Decode(&call) != nil || call.Method != "eth_chainId" {
				return nil, errors.New("expected a chain ID check")
			}
		}
		resp, err := fixture.RoundTrip(local)
		l.mu.Lock()
		defer l.mu.Unlock()
		switch local.URL.Path {
		case "/jsonrpc", "/wallet/broadcasthex", "/walletsolidity/gettransactioninfobyid":
			steps = append(steps, req.URL.Host+local.URL.Path)
		}
		if local.URL.Path == "/wallet/broadcasthex" && len(l.rental.attempts) == 1 {
			if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
				t.Error("the first accepted rent must lose its broadcast reply")
			}
			l.rental.dropReply = false
			l.rental.energyLimit, l.rental.delegated = 70_000, 80_000_000
		}
		return resp, err
	})
	run(t, s, Command{Action: "set-api", ID: preset.ID, Network: "tron", Provider: gridProvider, Fallback: publicNodeProvider})
	l.mu.Lock()
	steps = nil // Exclude API setup checks.
	l.rental.energyLimit, l.rental.dropReply = 0, true
	l.mu.Unlock()
	create := Command{Action: "batch-create", ID: preset.ID, Number: 1, Network: "tron", Name: "租金回执切换节点",
		Batch: &BatchInput{Mode: "rent", FeeLimit: "80", Rows: []BatchItem{{To: to, Amount: "15"}}}}
	task := run(t, s, create).(BatchTask)
	start := Command{Action: "batch-start", ID: preset.ID, Number: 1, Network: "tron", TaskID: task.ID, Revision: task.Revision, PIN: testPIN}
	run(t, s, start)
	done := waitDirectBatch(t, s, start, func(v BatchTask) bool { return v.State == "completed" || v.State == "paused" })
	attempts, receipts := l.snapshot()
	checkTronBatchPayments(t, task, done, attempts, receipts)
	for _, wire := range attempts {
		var tx core.Transaction
		if proto.Unmarshal(wire, &tx) != nil || len(tx.Signature) != 1 || len(tx.Signature[0]) != 65 {
			t.Fatal("each broadcast must carry exactly one signature")
		}
	}
	const verify = "tron-evm-rpc.publicnode.com/jsonrpc"
	const receipt = "tron-solidity-rpc.publicnode.com/walletsolidity/gettransactioninfobyid"
	want := []string{"api.trongrid.io/jsonrpc", "api.trongrid.io/wallet/broadcasthex",
		verify, receipt, verify, "tron-rpc.publicnode.com/wallet/broadcasthex", verify, receipt}
	if !slices.Equal(steps, want) {
		t.Fatalf("unexpected verification, broadcast or receipt order: %v", steps)
	}
	row := done.Rows[0]
	if done.State != "completed" || done.PendingHash != "" || done.FeeReview || done.FeeReserved != "0" ||
		done.RentalPaid != "2" || done.FeePaid != "0.355" || done.FeeUsed != done.FeePaid || len(row.PreviousRentalHashes) != 0 ||
		!slices.Equal(receipts, []string{row.RentalHash, row.Hash}) {
		t.Fatal("fallback changed the rental, payment or fees")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	payments := s.vault.data.Payments
	if len(payments) != 2 || payments[0].Hash != row.RentalHash || payments[0].BatchFee != "0.125" ||
		payments[1].Hash != row.Hash || payments[1].BatchFee != "0.23" {
		t.Fatal("expected exactly the two original signed journal entries with their own fees")
	}
}
