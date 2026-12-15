package racer

import (
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// WebRound 仅在一轮内共享实际返回的端点，不把申请前预留的运行时编号认作已分配。
// 同一端点即使已交给清理协程，也可能短暂出现在同轮其他出口查到的清单里。
type WebRound struct {
	mu        sync.RWMutex
	endpoints map[[2]string]bool
	recheck   map[string]bool
}

func (w *WebRound) Assigned(account, ep string) {
	if w == nil || ep == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.endpoints == nil {
		w.endpoints = map[[2]string]bool{}
	}
	w.endpoints[[2]string{account, ep}] = true
}
func (w *WebRound) Known(account, ep string) bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.endpoints[[2]string{account, ep}]
}

// ExplainsCountLag 只允许同轮、同账号、基线之外的已知端点解释一次计数差。
// 未列出的端点可解释计数偏多，已列出的端点可解释计数偏少，不能从两个方向重复抵扣。
// 此结果仅用于抑制即时误报，不能用于闭合线索、认领或释放。
func (w *WebRound) ExplainsCountLag(id string, base *ReviewSnapshot, seen map[string]bool, count int) bool {
	if w == nil || base == nil || base.Uncertain || count < 0 || count == len(seen) {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	delta := count - len(seen)
	missing := delta > 0
	for key := range w.endpoints {
		if key[0] != id || seen[key[1]] == missing || slices.Contains(base.Endpoints, key[1]) {
			continue
		}
		if missing {
			delta--
		} else {
			delta++
		}
	}
	return delta == 0
}

// Recheck 保留不完整申请的线索。限流或同轮胜出取消补查不等于已确认未分配。
func (w *WebRound) Recheck(account string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.recheck == nil {
		w.recheck = map[string]bool{}
	}
	w.recheck[account] = true
}

// 所有同轮出口已返回。未闭合的线索仍需在冷却后复核，已有胜者时由收尾流程检查。
func (w *WebRound) finish(c *continuousRun) {
	if w == nil || len(w.recheck) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range w.recheck {
		if rec := c.records[id]; rec != nil && len(rec.Claims) > 0 {
			rec.Isolated = true
		}
	}
}

// 预检、错误补查和正式回执共用同一冷却策略。
func WebAccountError(err error) error {
	var api *colab.APIError
	if errors.As(err, &api) {
		if api.StatusCode == http.StatusTooManyRequests || api.StatusCode == http.StatusPreconditionFailed {
			return &RateLimitError{StatusCode: api.StatusCode, CooldownSeconds: 90, Message: api.Error()}
		}
		if errors.Is(api, colab.ErrAuth) || errors.Is(api, colab.ErrBillingRestricted) {
			return api
		}
	}
	switch {
	case errors.Is(err, colab.ErrAuth):
		return colab.ErrAuth
	case errors.Is(err, colab.ErrBillingRestricted):
		return colab.ErrBillingRestricted
	case errors.Is(err, colab.ErrRateLimit):
		return &RateLimitError{StatusCode: http.StatusTooManyRequests, CooldownSeconds: 90}
	case errors.Is(err, colab.ErrTooManyAssignments):
		return &RateLimitError{StatusCode: http.StatusPreconditionFailed, CooldownSeconds: 90}
	}
	return nil
}
