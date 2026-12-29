package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fbsobreira/gotron-sdk/pkg/mnemonic"
	"github.com/shanshuiapi/shanshui-zifang/internal/atomicfile"
	"github.com/shanshuiapi/shanshui-zifang/internal/route"
	"github.com/shanshuiapi/shanshui-zifang/internal/wallet"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// Secrets travel only on the requesting management window's private stream.
// Wails events fan out to other windows and are unsuitable for this endpoint.
type walletHost struct {
	mu      sync.Mutex
	serial  sync.Mutex
	stream  *application.StreamConn
	routes  *route.Manager
	service *wallet.Service
}

func (h *walletHost) reset() {
	if h.stream != nil {
		_ = h.stream.Close()
		h.stream = nil
	}
	if h.service != nil {
		h.service.Close()
		h.service = nil
	}
}
func (h *walletHost) revokePayments() {
	h.mu.Lock()
	service := h.service
	h.mu.Unlock()
	if service != nil {
		service.RevokePayments()
	}
}
func (h *walletHost) disconnect() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.service != nil {
		h.service.Disconnect()
	}
}
func (h *walletHost) stop() { h.mu.Lock(); defer h.mu.Unlock(); h.reset() }
func (h *walletHost) setRoutes(m *route.Manager) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reset()
	h.routes = m
}
func (d *desktopApp) registerWallet(app *application.App, dir string) {
	app.HandleStream("wallet", func(conn *application.StreamConn) {
		w := conn.Window()
		if w == nil || d.mainWindow == nil || w.ID() != d.mainWindow.ID() {
			return
		}
		h := &d.wallet
		h.mu.Lock()
		manager := h.routes
		if manager == nil {
			h.mu.Unlock()
			return
		}
		if h.stream != nil {
			_ = h.stream.Close()
		}
		if h.service == nil {
			h.service = wallet.NewService(dir, func(key, id string) (wallet.Link, func(), error) {
				if id == "" {
					return nil, nil, errors.New("请先选择链路")
				}
				link, err := manager.Acquire(key, id, nil)
				if err != nil {
					return nil, nil, err
				}
				return link, func() { manager.Release(key) }, nil
			}, d.walletNotice)
		}
		service := h.service
		h.stream = conn
		h.mu.Unlock()
		h.serial.Lock()
		defer h.serial.Unlock()
		_, _ = service.Execute(conn.Context(), wallet.Command{Action: "cancel"})
		defer func() {
			h.mu.Lock()
			if h.stream == conn {
				_, _ = service.Execute(context.Background(), wallet.Command{Action: "cancel"})
				h.stream = nil
			}
			h.mu.Unlock()
		}()
		type request struct {
			Seq int
			CSV string
			wallet.Command
		}
		handle := func(ctx context.Context, req request) {
			var value any
			var err error
			if req.Action == "export-batch" {
				value, err = exportWalletCSV(ctx, req.CSV, d.secretLedger, func() (string, error) {
					return app.Dialog.SaveFile().AttachToWindow(w).SetFilename("转账任务.csv").AddFilter("转账结果 CSV", "*.csv").PromptForSingleSelection()
				})
			} else if req.Action == "export-words" {
				value, err = exportWalletWords(ctx, req.Words, d.secretLedger, func() (string, error) {
					return app.Dialog.SaveFile().AttachToWindow(w).SetFilename("助记词.txt").AddFilter("明文文本", "*.txt").PromptForSingleSelection()
				})
			} else {
				value, err = executeWalletCommand(ctx, req.Command, service.Execute, app.Browser.OpenURL)
			}
			reply := struct {
				Seq          int
				Value        any
				Error        string
				RepairID     string `json:",omitempty"`
				RetryAt      int64  `json:",omitempty"`
				AccessDenied bool   `json:",omitempty"`
			}{Seq: req.Seq, Value: value}
			if err != nil {
				reply.Error = err.Error()
				switch req.Action {
				case "quote", "quote-rental", "check-rental":
					reply.RetryAt = wallet.QuoteRetryAt(err)
					reply.AccessDenied = wallet.APIAccessDenied(err)
				}
				var repair *wallet.RepairRequired
				if errors.As(err, &repair) {
					reply.RepairID = repair.ID
				}
			}
			if conn.SendJSON(reply) != nil {
				_ = conn.Close()
			}
		}

		for conn.Context().Err() == nil {
			frame, err := conn.Receive()
			if err != nil {
				return
			}
			var req request
			err = json.Unmarshal(frame, &req)
			clear(frame)
			if err != nil || conn.Context().Err() != nil {
				return
			}
			handle(conn.Context(), req)
		}
	})
}

func executeWalletCommand(ctx context.Context, q wallet.Command, execute func(context.Context, wallet.Command) (any, error), open func(string) error) (any, error) {
	// Both destinations use the same scoped ledger check. Only the original
	// system-browser command may hand the link to the operating system.
	urlOnly := q.Action == "transaction-explorer-url"
	if urlOnly {
		q.Action = "explore-transaction"
	}
	value, err := execute(ctx, q)
	if err != nil || q.Action != "explore-transaction" {
		return value, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	url, ok := value.(string)
	if !ok || url == "" {
		return nil, errors.New("无法生成这笔交易的链上详情地址")
	}
	if urlOnly {
		return url, nil
	}
	if err := open(url); err != nil {
		return nil, errors.New("无法打开系统浏览器，请检查默认浏览器设置")
	}
	return true, nil
}

func exportWalletWords(ctx context.Context, words, ledger string, choose func() (string, error)) (bool, error) {
	if mnemonic.Validate(words) != nil {
		return false, errors.New("助记词格式不正确")
	}
	return saveWalletText(ctx, words+"\n", ".txt", ledger, choose)
}

func exportWalletCSV(ctx context.Context, csv, ledger string, choose func() (string, error)) (bool, error) {
	if !strings.HasPrefix(csv, "\uFEFF\"序号\",\"收款地址\",\"金额 USDT\"") || len(csv) > 4<<20 {
		return false, errors.New("转账结果格式或大小异常")
	}
	return saveWalletText(ctx, csv, ".csv", ledger, choose)
}

func saveWalletText(ctx context.Context, text, extension, ledger string, choose func() (string, error)) (bool, error) {
	file, err := choose()
	if err != nil {
		if err.Error() == "cancelled by user" {
			return false, nil
		}
		return false, err
	}
	if file == "" || file == "." {
		return false, nil
	}
	if !strings.EqualFold(filepath.Ext(file), extension) {
		return false, errors.New("请另存为 " + extension + " 文件")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	data := []byte(text)
	defer clear(data)
	if err := atomicfile.WriteSecret(file, data, ledger); err != nil {
		return false, errors.New("导出文件写入失败，请检查保存位置")
	}
	return true, nil
}
