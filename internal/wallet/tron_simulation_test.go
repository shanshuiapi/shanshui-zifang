package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTronSimulationDiagnostics(t *testing.T) {
	const private = "private-node-payload"
	for _, tc := range []struct {
		name  string
		reply map[string]any
		want  string
		retry time.Duration
	}{
		{"missing", map[string]any{}, "缺少执行结果", -1},
		{"unknown", map[string]any{"result": map[string]any{"result": false, "code": private, "message": private}}, "未提供可识别", -1},
		{"busy", map[string]any{"result": map[string]string{"code": "SERVER_BUSY", "message": private}}, "SERVER_BUSY", 3 * time.Second},
		{"limited", map[string]any{"Error": "Too many requests " + private}, "请求受限", 30 * time.Second},
		{"validation", map[string]any{"result": map[string]string{"code": "CONTRACT_VALIDATE_ERROR", "message": private}}, "合约校验", -1},
		{"hex revert", map[string]any{"result": map[string]any{"result": true, "message": hex.EncodeToString([]byte("REVERT opcode executed " + private))}}, "REVERT", -1},
		{"time", map[string]any{"result": map[string]string{"code": "CONTRACT_EXE_ERROR", "message": "CPU timeout " + private}}, "OUT_OF_TIME", -1},
		{"conflict", map[string]any{"result": map[string]string{"code": "SERVER_BUSY"}, "transaction": map[string]any{"ret": []map[string]string{{"contractRet": "OUT_OF_ENERGY"}}}}, "OUT_OF_ENERGY", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := node{networks[2], &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/wallet/triggerconstantcontract" {
					t.Fatal("unexpected request")
				}
				return apiReply(tc.reply, http.StatusOK), nil
			})}}
			_, err := c.tokenBalance(t.Context(), tierTestAddress(1), tronUSDT)
			if err == nil || !strings.Contains(err.Error(), "代币余额查询失败") || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), private) {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			r := batchRun{node: c}
			if delay, cause := r.retryDraft(err); delay != tc.retry || (cause != nil) != (delay < 0) {
				t.Fatalf("retry %s: %v", delay, cause)
			}
		})
	}
	r := batchRun{}
	canceled := tronSimulationError{operation: "代币转账模拟", cause: nodeTransportError{error: context.Canceled}}
	if delay, err := r.retryDraft(canceled); delay >= 0 || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled simulation retried")
	}
}
