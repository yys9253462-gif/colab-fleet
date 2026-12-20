package racer

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// WebRound 仅在一轮内共享实际返回的端点，不把申请前预留的运行时编号认作已分配。
// 同一端点即使已交给清理协程，也可能短暂出现在同轮其他出口查到的清单里。
type WebRound struct {
	mu         sync.RWMutex
	endpoints  map[[2]string]bool
	recheck    map[string]bool
	incomplete map[string]bool
}

// ErrAccountRechecking 同账号本轮已有创建回执不完整、尚未核实。后续出口不得再发出创建请求。
// 包装 ErrAllocationSuspended，回执层据此确认这次没有发出申请。
var ErrAccountRechecking = fmt.Errorf("%w：同账号有创建回执不完整，暂停本轮后续申请", colab.ErrAllocationSuspended)

// Incomplete 记录本轮出现了不完整的创建回执，并立即挡住同账号后续出口的新申请。
func (w *WebRound) Incomplete(account string) {
	if w == nil {
		return
	}
	w.Recheck(account)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.incomplete == nil {
		w.incomplete = map[string]bool{}
	}
	w.incomplete[account] = true
}

func (w *WebRound) Blocked(account string) bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.incomplete[account]
}

func (w *WebRound) hasRecheck(account string) bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.recheck[account]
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

// ExplainsCountLag 只允许同轮、同账号、基线之外的已知端点解释同方向的计数差。
// 未列出的已知端点数量可覆盖偏多计数（delta > 0），已列出的已知端点数量可覆盖偏少计数（delta < 0），严格禁止双向抵扣。
// 此结果仅用于抑制即时误报，不能用于闭合线索、认领或释放。
func (w *WebRound) ExplainsCountLag(id string, base *ReviewSnapshot, seen map[string]bool, count int) bool {
	if w == nil || base == nil || base.Uncertain || count < 0 || count == len(seen) {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	delta := count - len(seen)
	missing := delta > 0
	avail := 0
	for key := range w.endpoints {
		if key[0] != id || seen[key[1]] == missing || slices.Contains(base.Endpoints, key[1]) {
			continue
		}
		avail++
	}
	need := delta
	if need < 0 {
		need = -need
	}
	return avail >= need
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
	w.finishWithWinner(c, nil)
}

// finishWithWinner 在整轮收尾时按未闭合线索隔离账号，显式排除本轮已选定胜卡自身端点线索，
// 防止同号并发一路胜出、一路代理断流核清时把胜卡账号误写为 Isolated=true 污损检查点。
func (w *WebRound) finishWithWinner(c *continuousRun, winner *winnerEntry) {
	if w == nil || len(w.recheck) == 0 || c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range w.recheck {
		rec := c.records[id]
		if rec == nil || len(rec.Claims) == 0 {
			continue
		}
		hasNonWinnerOpen := false
		for _, cl := range rec.Claims {
			if cl.Resolved {
				continue
			}
			if winner != nil && winner.res != nil && id == winner.account.id && cl.Endpoint != "" && cl.Endpoint == winner.res.ColabEndpoint {
				continue
			}
			hasNonWinnerOpen = true
			break
		}
		if hasNonWinnerOpen {
			rec.Isolated = true
		}
	}
}

// finishAccount 在错峰流水线中单个账号本波全部出口返回后收尾该账号：
// 1）若本波无不完整回执与待核对标记，清理其本波已知端点以便安全进入下一波并返回 true；
// 2）若本波曾置 incomplete/recheck（例如方案 B ErrCLIProxyIdle 代理断流三次核清并闭合线索），
//
//	但该账号已无任何未闭合线索、未被隔离且无未结清人工端点，安全清除本波标记并返回 true，避免冻结整段 3 分钟窗口；
//
// 3）若仍存在未闭合线索或已处于隔离态，保留现场并置 Isolated=true，返回 false。
func (w *WebRound) finishAccount(account string, c *continuousRun) bool {
	if w == nil || account == "" {
		return true
	}
	w.mu.Lock()
	hasRecheck := w.recheck[account]
	isIncomplete := w.incomplete[account]
	if !hasRecheck && !isIncomplete {
		for key := range w.endpoints {
			if key[0] == account {
				delete(w.endpoints, key)
			}
		}
		w.mu.Unlock()
		return true
	}
	w.mu.Unlock()

	if c != nil {
		c.mu.Lock()
		rec := c.records[account]
		cleanAccount := rec == nil || (openClaimCount(rec.Claims) == 0 && !rec.Isolated && rec.ManualEndpoint == "")
		if !cleanAccount && hasRecheck && rec != nil && openClaimCount(rec.Claims) > 0 {
			rec.Isolated = true
		}
		c.mu.Unlock()
		if cleanAccount {
			w.mu.Lock()
			delete(w.recheck, account)
			delete(w.incomplete, account)
			for key := range w.endpoints {
				if key[0] == account {
					delete(w.endpoints, key)
				}
			}
			w.mu.Unlock()
			return true
		}
	}
	return false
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
