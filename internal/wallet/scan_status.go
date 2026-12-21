package wallet

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"time"
)

// Successful timestamps live in the encrypted snapshot. Failures and backoff
// belong to this session's current route and must not outlive it.
type ScanIssue struct {
	Message string
	RetryAt int64
	delay   time.Duration
}

type scanIssues struct {
	monitor, archive *ScanIssue
}

// Never expose raw transport errors, provider responses, URLs or local paths.
func scanErrorText(err error) string {
	var unavailable archiveUnavailable
	var temporary nodeTransportError
	var path *fs.PathError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "查询超时"
	case errors.As(err, &path):
		return "本地记录写入失败"
	case errors.Is(err, errAPIDailyLimit):
		return errAPIDailyLimit.Error()
	case errors.Is(err, errAPIRateLimit):
		return "节点请求受限，稍后自动重试"
	case strings.Contains(err.Error(), "HTTP 429"), strings.Contains(err.Error(), "HTTP 529"):
		return "服务繁忙或请求受限"
	case strings.Contains(err.Error(), "HTTP 401"), strings.Contains(err.Error(), "HTTP 403"):
		return "服务拒绝访问，请检查 API 节点授权"
	case errors.As(err, &temporary):
		if temporary.throttled {
			return "服务繁忙或请求受限"
		}
		return "节点暂时不可用，稍后自动重试"
	case errors.As(err, &unavailable):
		return "节点缺少历史数据"
	case strings.Contains(err.Error(), "已保存的确认区块"):
		return "等待核对已保存的区块"
	default:
		return "同步未完成，请检查节点或链路"
	}
}

// All calls take place under the session lock. Live and historical attempts
// can finish in either order, and each can only clear its own issue.
func (s *Session) recordScanIssue(key string, archive bool, message string, delay time.Duration) {
	issues := s.scanIssues[key]
	var issue *ScanIssue
	if message != "" {
		issue = &ScanIssue{Message: message, RetryAt: time.Now().Add(delay).UnixMilli(), delay: delay}
	}
	if archive {
		issues.archive = issue
	} else {
		issues.monitor = issue
	}
	if issues == (scanIssues{}) {
		delete(s.scanIssues, key)
		return
	}
	if s.scanIssues == nil {
		s.scanIssues = make(map[string]scanIssues)
	}
	s.scanIssues[key] = issues
}
