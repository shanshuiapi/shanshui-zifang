package wallet

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Service belongs to the application. A disconnected management page leaves
// already-open wallets and their read-only monitoring alive until explicit lock.
type Service struct {
	mu           sync.Mutex
	dir          string
	connect      Connect
	active       *Session
	opened       map[string]*monitor
	slots        chan struct{}
	archiveSlots chan struct{}
	notice       func(ScanNotice)
	closed       bool
}

func NewService(dir string, connect Connect, notice func(ScanNotice)) *Service {
	return &Service{dir: dir, connect: connect, active: NewSession(dir, connect), opened: map[string]*monitor{}, slots: make(chan struct{}, 2), archiveSlots: make(chan struct{}, 1), notice: notice}
}
func (p *Service) clear() {
	for _, w := range p.opened {
		w.s.mu.Lock()
		w.s.clearAuthorizations()
		w.s.mu.Unlock()
	}
	for _, w := range p.opened {
		w.stop()
	}
	for _, w := range p.opened {
		<-w.done
		w.s.Close()
	}
	clear(p.opened)
	p.active = NewSession(p.dir, p.connect)
}
func (p *Service) Disconnect() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range p.opened {
		w.interrupt(true)
		w.s.mu.Lock()
		w.s.detach()
		w.s.mu.Unlock()
	}
}
func (p *Service) Close() { p.mu.Lock(); defer p.mu.Unlock(); p.closed = true; p.clear() }
func (p *Service) switchTo(s *Session) {
	if p.active != s {
		p.active.mu.Lock()
		p.active.clearSingleUse()
		p.active.draft = nil
		p.active.preview = nil
		p.active.mu.Unlock()
		p.active = s
	}
}
func (p *Service) Execute(ctx context.Context, q Command) (any, error) {
	// Capture before waiting on either mutex. A lock notification can arrive
	// while a different wallet is still waiting on its node.
	q.epoch = paymentEpoch.Load()
	if q.Action == "lock" {
		InvalidatePaymentGrants()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("钱包服务已关闭")
	}
	s := p.active
	switch q.Action {
	case "lock":
		p.clear()
		s = p.active
		q.Action = "view"
	case "select-wallet":
		w := p.opened[q.ID]
		if w == nil {
			return nil, errors.New("请先解锁该钱包")
		}
		s = w.s
		p.switchTo(s)
		q.Action = "view"
	case "create", "import", "unlock":
		id := q.ID
		if q.Action != "unlock" {
			seed, err := importSecret(q.Words, q.Extension)
			if err != nil {
				return nil, err
			}
			id = seed.id()
			seed.clear()
		}
		if w := p.opened[id]; w != nil {
			s = w.s
		} else {
			s = NewSession(p.dir, p.connect)
			s.requests = p.active.requests
		}
	case "refresh":
		if w := p.opened[s.vault.account.ID]; w != nil {
			if q.Network != s.network.ID {
				return nil, errors.New("钱包网络已切换")
			}
			if s.link == nil || s.link.Status().State != "ready" {
				return nil, errors.New("请先连接钱包链路")
			}
			w.prioritize(true)
			return true, nil
		}
		return nil, errors.New("请先解锁钱包")
	case "sync":
		return nil, errors.New("请使用钱包后台刷新")
	}
	if q.requiresFreeTronAddress() || q.Action == "retry" || q.Action == "batch-start" || q.Action == "batch-retry" || q.Action == "batch-renew" {
		if p.anotherWalletUsesTronAddress(s) {
			return nil, errTronBatchBusy
		}
	}
	var apiMonitor *monitor
	if w := p.opened[s.vault.account.ID]; w != nil {
		switch q.Action {
		case "set-api":
			// Block new reads between canceling registered workers and saving
			// the new endpoints, including workers still waiting for a slot.
			apiMonitor = w
			s.mu.Lock()
			w.changingAPI = true
			s.mu.Unlock()
			w.interrupt(true)
		case "older-history", "bind", "import", "unlock":
			w.interrupt(true)
		case "network", "select-account", "add-account":
			// Reprioritize the visible balance without canceling an older page
			// already being read for this wallet on its bound route.
			w.interrupt(false)
		}
	}
	if q.Action == "older-history" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		select {
		case p.slots <- struct{}{}:
			defer func() { <-p.slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	value, err := s.execute(ctx, q)
	if apiMonitor != nil {
		s.mu.Lock()
		apiMonitor.changingAPI = false
		s.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	if q.Action == "create" || q.Action == "import" || q.Action == "unlock" {
		p.switchTo(s)
		id := s.vault.account.ID
		if p.opened[id] == nil {
			p.opened[id] = newMonitor(s, p.slots, p.archiveSlots, p.notice)
		}
		for _, w := range p.opened {
			if w.s != s {
				w.s.mu.Lock()
				w.s.wallets = nil
				w.s.mu.Unlock()
			}
		}
	}
	if w := p.opened[s.vault.account.ID]; w != nil {
		switch q.Action {
		case "reset-history":
			w.restartHistory(scanPick{network: q.Network, index: q.Number - 1})
		case "set-api":
			w.prioritize(true) // Do not rate-limit the first refresh on the newly selected node.
		case "create", "import", "unlock", "bind", "add-account", "select-account", "network", "add-token", "add-network", "send", "retry":
			w.prioritize(false)
		}
	}
	if v, ok := value.(View); ok {
		// A different wallet's task cannot be opened from this task list.
		if p.anotherWalletUsesTronAddress(s) {
			v.BatchBusy = true
			v.BatchReplayHash = ""
			v.BatchRentalRestore = nil
		}
		if w := p.opened[v.Open.ID]; w != nil {
			v.Syncing = w.busy(v.Network, v.Number)
		}
		for id := range p.opened {
			v.Unlocked = append(v.Unlocked, id)
		}
		value = v
	}
	return value, nil
}
