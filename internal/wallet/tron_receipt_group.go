package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
)

// Each wallet session owns its group. Even within the same session, changing
// routes, clients, providers or credentials must start a separate read.
type receiptGroup struct {
	pending sync.Map // receiptKey -> *receiptRead
}

type receiptKey struct {
	client                      *http.Client
	route                       uint64
	chain                       int64
	network, rpc, indexer, hash string
	api                         apiEndpoints
}

type receiptRead struct {
	done     chan struct{}
	canceled <-chan struct{}
	raw      json.RawMessage
	err      error
}

// Share only the in-flight response bytes. Each caller decodes its own
// receipt and performs its existing payment, history or delegation checks.
func (c node) readTronReceipt(ctx context.Context, hash string, out any) error {
	const path = "/walletsolidity/gettransactioninfobyid"
	body := map[string]string{"value": hash}
	if c.receipts == nil {
		return c.post(ctx, path, body, out)
	}
	key := receiptKey{client: c.http, route: c.quotaRoute, chain: c.ChainID,
		network: c.ID, rpc: c.rpc, indexer: c.indexer, hash: hash, api: c.api}
	reads := &c.receipts.pending
	mine := &receiptRead{done: make(chan struct{}), canceled: ctx.Done()}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, loaded := reads.LoadOrStore(key, mine)
		read := value.(*receiptRead)
		if !loaded {
			read.err = c.post(ctx, path, body, &read.raw)
			if err := ctx.Err(); err != nil {
				read.err = err
			}
			reads.CompareAndDelete(key, read)
			close(read.done)
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-read.canceled:
				// A canceled transport may still be unwinding. A live waiter
				// can replace it before it returns without losing the new read.
				reads.CompareAndDelete(key, read)
				continue
			case <-read.done:
				if errors.Is(read.err, context.Canceled) || errors.Is(read.err, context.DeadlineExceeded) {
					continue
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if read.err != nil {
			return read.err
		}
		if err := json.Unmarshal(read.raw, out); err != nil {
			return err
		}
		return ctx.Err()
	}
}
