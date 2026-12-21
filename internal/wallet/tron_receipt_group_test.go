package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func receiptTestNetwork() Network {
	s := Session{vault: &Vault{}}
	n := Network{ID: "tron", Tron: true, rpc: "https://node.invalid", Assets: []Asset{{Symbol: "TRX", Decimals: 6}}}
	return s.configuredNetwork(n, walletAPIConfig{})
}

func TestTRONReceiptConcurrentReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hash := strings.Repeat("a", 64)
		release := make(chan struct{})
		var calls atomic.Int32
		c := node{receiptTestNetwork(), &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
			var body struct{ Value string }
			if req.URL.Path != "/walletsolidity/gettransactioninfobyid" || json.NewDecoder(req.Body).Decode(&body) != nil || body.Value != hash {
				t.Error("unexpected receipt request")
			}
			n := calls.Add(1)
			<-release
			if n > 1 {
				return apiReply(struct{}{}, http.StatusOK), nil
			}
			// A native fee can be settled, but delegation checks require a resource receipt.
			return apiReply(map[string]any{"id": hash, "fee": 125000, "blockNumber": 42, "blockTimeStamp": nowMS()}, http.StatusOK), nil
		})}}
		entry := Entry{Activity: Activity{Hash: hash, Asset: "native"}, TaskID: "batch"}
		go func() {
			ctx := withWalletPriority(t.Context(), priorityArchive)
			if _, err := c.tronReceiptRows(ctx, "owner", 0, nowMS(), nil, map[string]int64{hash: 0}); err != nil {
				t.Errorf("history: %v", err)
			}
		}()
		synctest.Wait()
		go func() {
			state, err := c.tronReceipt(withWalletPriority(t.Context(), priorityPayment), &entry)
			if err != nil || state != "confirmed" || entry.BatchFee != "0.125" {
				t.Errorf("payment: %s, fee %q, %v", state, entry.BatchFee, err)
			}
		}()
		go func() {
			task := BatchTask{Network: c.ID, Mode: "rent", From: "owner"}
			row := BatchRow{State: "energy", RentalHash: hash, RentalAddress: "provider", RentalAmount: "2"}
			if _, err := c.batchRentalDelegations(t.Context(), task, row); err == nil || !strings.Contains(err.Error(), "租金回执缺少") {
				t.Errorf("delegation did not apply its own checks: %v", err)
			}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("concurrent reads: %d", calls.Load())
		}
		if state, err := c.tronReceipt(t.Context(), &entry); err != nil || state != "unknown" || calls.Load() != 2 {
			t.Fatalf("completed result was reused: %s, %v", state, err)
		}
	})
}

func TestTRONReceiptIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		base := node{receiptTestNetwork(), &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			<-release
			return apiReply(struct{}{}, http.StatusOK), nil
		})}}
		hash := strings.Repeat("a", 64)
		read := func(c node, id string) {
			if err := c.readTronReceipt(t.Context(), id, &struct{}{}); err != nil {
				t.Error(err)
			}
		}
		changes := []func(*node){
			func(c *node) { c.Network = receiptTestNetwork() },
			func(c *node) { c.http = &http.Client{Transport: base.http.Transport} },
			func(c *node) { c.quotaRoute++ },
			func(c *node) { c.ID = "other" },
			func(c *node) { c.ChainID++ },
			func(c *node) { c.rpc += "/other" },
			func(c *node) { c.api.solidity = "https://solidity.invalid" },
			func(c *node) { c.api.key = "fixture" },
			func(c *node) { c.receipts = nil },
		}
		go read(base, hash)
		go read(base, strings.Repeat("b", 64))
		for _, change := range changes {
			c := base
			change(&c)
			go read(c, hash)
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		if got, want := int(calls.Load()), len(changes)+2; got != want {
			t.Fatalf("isolated calls shared a receipt: got %d, want %d", got, want)
		}
	})
}

func TestTRONReceiptCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, next := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		c := node{receiptTestNetwork(), &http.Client{Transport: testAPITransport(func(*http.Request) (*http.Response, error) {
			id := calls.Add(1)
			if id == 1 {
				<-first // The transport returns a late success even after the caller expires.
			} else {
				<-next
			}
			return apiReply(map[string]int32{"id": id}, http.StatusOK), nil
		})}}
		type result struct {
			ID  int
			err error
		}
		read := func(ctx context.Context) *result {
			r := new(result)
			go func() { r.err = c.readTronReceipt(ctx, strings.Repeat("a", 64), r) }()
			synctest.Wait()
			return r
		}
		short, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		owner := read(short)
		ctx, cancel := context.WithCancel(t.Context())
		waiter := read(ctx)
		live := read(t.Context())
		cancel()
		synctest.Wait()
		if !errors.Is(waiter.err, context.Canceled) || waiter.ID != 0 || calls.Load() != 1 {
			t.Error("canceling a waiter interfered with the live read")
		}
		time.Sleep(time.Second) // Advance the isolated clock past the first caller's deadline.
		synctest.Wait()
		if calls.Load() != 2 {
			t.Error("live waiter did not replace the expired operation")
		}
		close(first)
		synctest.Wait()
		joined := read(t.Context())
		close(next)
		synctest.Wait()
		if !errors.Is(owner.err, context.DeadlineExceeded) || owner.ID != 0 || live.err != nil || live.ID != 2 || joined.err != nil || joined.ID != 2 || calls.Load() != 2 {
			t.Fatalf("expired result leaked or displaced its replacement: owner %+v live %+v joined %+v", owner, live, joined)
		}
	})
}
