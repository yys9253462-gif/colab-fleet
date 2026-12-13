// 本文件封装单次任务的拨号器管理、已确认分配的运行时补释和提供方报错转换。
package racer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// dialerPool 管理单次抢卡任务期间按需创建的全部代理拨号器，确保故障时立即驱逐并在任务结束时 100% 关闭零泄漏。
type dialerPool struct {
	mu      sync.Mutex
	dials   map[string]DialFunc
	nodeCl  map[string]func() error
	closers []func() error
	seenCl  map[string]struct{}
}

func newDialerPool() *dialerPool {
	return &dialerPool{
		dials:  make(map[string]DialFunc),
		nodeCl: make(map[string]func() error),
		seenCl: make(map[string]struct{}),
	}
}

func (p *dialerPool) registerSlotClosers(slots []RegionExitSlot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sl := range slots {
		for _, cand := range sl.Candidates {
			if cand.Close != nil {
				key := "slot:" + cand.NodeID
				if _, ok := p.seenCl[key]; !ok {
					p.seenCl[key] = struct{}{}
					p.closers = append(p.closers, cand.Close)
				}
			}
		}
	}
}

func (p *dialerPool) acquireDial(ctx context.Context, cand *RegionCandidate) (DialFunc, error) {
	if cand == nil || cand.IsDirect {
		return nil, nil
	}
	if cand.Dial != nil {
		return cand.Dial, nil
	}
	if cand.OpenDialer == nil {
		return nil, nil
	}

	p.mu.Lock()
	if existing, ok := p.dials[cand.NodeID]; ok {
		p.mu.Unlock()
		return existing, nil
	}
	p.mu.Unlock()

	dial, closeFn, err := cand.OpenDialer(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &ProxyRouteError{Message: err.Error()}
	}

	p.mu.Lock()
	if existing, ok := p.dials[cand.NodeID]; ok {
		p.mu.Unlock()
		if closeFn != nil {
			_ = closeFn()
		}
		return existing, nil
	}
	p.dials[cand.NodeID] = dial
	if closeFn != nil {
		p.nodeCl[cand.NodeID] = closeFn
	}
	p.mu.Unlock()
	return dial, nil
}

// evict 在代理节点熔断或探测超时时驱逐并关闭其损坏的拨号器缓存，确保冷却期结束后按需重建全新拨号器。
func (p *dialerPool) evict(nodeID string) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return
	}
	p.mu.Lock()
	delete(p.dials, cleanID)
	closeFn := p.nodeCl[cleanID]
	delete(p.nodeCl, cleanID)
	p.mu.Unlock()
	if closeFn != nil {
		_ = closeFn()
	}
}

func (p *dialerPool) closeAll() {
	p.mu.Lock()
	list := make([]func() error, 0, len(p.closers)+len(p.nodeCl))
	list = append(list, p.closers...)
	for _, fn := range p.nodeCl {
		if fn != nil {
			list = append(list, fn)
		}
	}
	p.closers = nil
	clear(p.dials)
	clear(p.nodeCl)
	clear(p.seenCl)
	p.mu.Unlock()

	for _, fn := range list {
		if fn != nil {
			_ = fn()
		}
	}
}

// 释放需要独立于抢卡取消。原生 CLI 还要等待同账号的创建回执落盘，再执行停机和两轮清单核实。
func (s *Service) releaseWithGuard(parentCtx context.Context, req ReleaseRequest) (bool, error) {
	base := context.Background()
	if parentCtx != nil {
		base = context.WithoutCancel(parentCtx)
	}
	timeout := 15 * time.Second
	if req.CLISessionName != "" && req.Mode == "live" {
		timeout = 3 * time.Minute
	}
	relCtx, cancel := context.WithTimeout(base, timeout)
	defer cancel()
	return s.allocator.Release(relCtx, req)
}

// FormatProbeErrorCN 将谷歌机房 503/400/403/429 等冗长英文报错清洗为简洁清晰的简体中文提示，同时执行敏感信息脱敏。
func FormatProbeErrorCN(raw string) string {
	sanitized := SanitizeErrorText(raw, 220)
	if strings.Contains(sanitized, "谷歌机房分配") && strings.Contains(sanitized, "等待超时") {
		return sanitized
	}
	lower := strings.ToLower(sanitized)
	switch {
	case (strings.Contains(lower, "代理") || strings.Contains(lower, "proxy")) &&
		(strings.Contains(lower, "503") || strings.Contains(lower, "service unavailable")):
		return "代理出口暂时不可用（503）"
	case strings.Contains(lower, "http 503") || strings.Contains(lower, "503 service unavailable"):
		return "目标机房当前无空闲显卡库存（503）"
	case strings.Contains(lower, "400") && (strings.Contains(lower, "accelerator") || strings.Contains(lower, "bad request") || strings.Contains(lower, "invalid") || strings.Contains(lower, "unsupported")):
		return "当前账号暂不支持所选显卡档位或机型参数（400），建议核对账号订阅档位或更换显卡优先级"
	case strings.Contains(lower, "not available in your country") || strings.Contains(lower, "geo") || strings.Contains(lower, "地区受限"):
		return "当前出口所在国家/地区受谷歌服务限制（403），已建议切换其他推荐地区"
	case strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "billing"):
		return "账号算力配额不足或计费状态受限，请核查计算单元余额与订阅状态"
	case strings.Contains(lower, "401") || strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "invalid_grant"):
		return "账号授权令牌已失效，请前往账号管理重新完成开放授权"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "timed out"):
		return "连接目标机房或出口代理超时"
	case strings.Contains(lower, "tls handshake") || strings.Contains(lower, "x509:") || strings.Contains(lower, "sslerror"):
		return "安全传输握手失败，建议排查代理节点连通性或切换其他国家线路"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe") || strings.Contains(lower, "unexpected eof") || lower == "eof":
		return "远端连接被中断或拒绝"
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "lookup "):
		return "域名解析失败，请检查服务器网络或代理节点配置"
	default:
		return sanitized
	}
}
