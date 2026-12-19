// 包 gateway 的实时在途并发计数与前缀缓存亲和（忙时自动溢出）智能分流实现。
package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// cacheAwareOverflowDelta 定义「缓存亲和」触发忙时溢出的并发差阈值：
// 当亲和卡实时在途请求数比池中最闲健康卡多出 >= 2 时，自动溢出到最闲卡，防止长任务排队拖垮首字延迟。
const cacheAwareOverflowDelta int64 = 2

// 对话前缀指纹独立字节预算：为 system/developer 与首轮 user 分别预留 2048 字节，
// 防止超过 4KB 的长系统提示词耗尽预算并丢弃首轮 user 导致不同会话撞键。
const (
	maxAffinitySystemBytes = 2048
	maxAffinityUserBytes   = 2048
	maxAffinityPrefixBytes = maxAffinitySystemBytes + maxAffinityUserBytes
)

// inFlightCounterEntry 为单节点维护无锁在途并发计数与最近空闲时间戳，配合哨兵值 -1 支持安全回收防 ABA。
type inFlightCounterEntry struct {
	count        atomic.Int64 // >= 0 表示当前在途请求数；-1 表示已标记回收淘汰
	lastIdleUnix atomic.Int64 // 最近一次归零的 Unix 秒时间戳
}

// beginNodeInFlight 将指定节点的实时在途请求数原子 +1，并返回幂等释放函数。
// 必须配合 defer release() 使用，确保流式结束、出错或客户端取消时计数严格归零。
func (s *Service) beginNodeInFlight(nodeID string) func() {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return func() {}
	}
	entry := s.acquireInFlightEntry(cleanID)
	var released atomic.Bool
	return func() {
		if released.CompareAndSwap(false, true) {
			if entry.count.Add(-1) == 0 {
				entry.lastIdleUnix.Store(time.Now().Unix())
			}
		}
	}
}

// acquireInFlightEntry 无锁获取节点在途计数器并原子 +1；若恰好撞上后台回收标记（-1）则自动删旧重建，杜绝 ABA。
func (s *Service) acquireInFlightEntry(nodeID string) *inFlightCounterEntry {
	for {
		var entry *inFlightCounterEntry
		if raw, ok := s.inflight.Load(nodeID); ok {
			entry = raw.(*inFlightCounterEntry)
		} else {
			fresh := &inFlightCounterEntry{}
			actual, _ := s.inflight.LoadOrStore(nodeID, fresh)
			entry = actual.(*inFlightCounterEntry)
		}
		for {
			cur := entry.count.Load()
			if cur < 0 {
				// 已被回收协程标为淘汰，移除旧指针后重试装载新项。
				s.inflight.CompareAndDelete(nodeID, entry)
				break
			}
			if entry.count.CompareAndSwap(cur, cur+1) {
				return entry
			}
		}
	}
}

// NodeInFlightCount 返回指定节点此刻正在执行的实时请求数（并发安全、零数据库查询）。
func (s *Service) NodeInFlightCount(nodeID string) int64 {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return 0
	}
	raw, ok := s.inflight.Load(cleanID)
	if !ok {
		return 0
	}
	if n := raw.(*inFlightCounterEntry).count.Load(); n > 0 {
		return n
	}
	return 0
}

// pruneInactiveInFlight 回收已不在活跃节点集合中且已归零超宽限期的在途计数条目，防长期频繁换卡缓慢占内存。
func (s *Service) pruneInactiveInFlight(activeNodeIDs map[string]struct{}, now time.Time, idleGrace time.Duration) int {
	cutoffUnix := now.Add(-idleGrace).Unix()
	evicted := 0
	s.inflight.Range(func(k, v any) bool {
		nid, ok := k.(string)
		if !ok {
			return true
		}
		if _, active := activeNodeIDs[nid]; active {
			return true
		}
		entry, ok := v.(*inFlightCounterEntry)
		if !ok {
			return true
		}
		if entry.count.Load() != 0 {
			return true
		}
		lastIdle := entry.lastIdleUnix.Load()
		if lastIdle > 0 && lastIdle > cutoffUnix {
			return true
		}
		// 仅在 count 严格为 0 时 CAS 置为淘汰哨兵 -1，避免并发 beginNodeInFlight 产生 ABA 计数丢失。
		if entry.count.CompareAndSwap(0, -1) {
			s.inflight.CompareAndDelete(nid, entry)
			evicted++
		}
		return true
	})
	return evicted
}

// extractChatAffinityKey 从请求头与对话载荷中提取稳定的哈希亲和键（零明文留存，不落库不打日志）。
// 优先级：显式会话/缓存头 -> prompt_cache_key -> 系统提示词（含 Anthropic 顶层 system）与首轮用户消息前缀指纹 -> user / metadata.user_id 兜底。
func extractChatAffinityKey(headers http.Header, payload map[string]any) string {
	if headers != nil {
		for _, h := range []string{"X-Session-Id", "X-Nexus-Session", "X-Conversation-Id"} {
			if val := strings.TrimSpace(headers.Get(h)); val != "" {
				return hashAffinityText("hdr:" + h + "\x00" + truncateUTF8Bytes(val, 512))
			}
		}
	}
	if payload != nil {
		if val, ok := payload["prompt_cache_key"].(string); ok {
			if clean := strings.TrimSpace(val); clean != "" {
				return hashAffinityText("fld:prompt_cache_key\x00" + truncateUTF8Bytes(clean, 512))
			}
		}
		if fp := buildPayloadPrefixFingerprint(payload); fp != "" {
			return hashAffinityText("msg\x00" + fp)
		}
		// user 与 metadata.user_id 语义偏向终端用户而非单会话，降级至消息前缀指纹之后仅作无文本场景兜底。
		if val, ok := payload["user"].(string); ok {
			if clean := strings.TrimSpace(val); clean != "" {
				return hashAffinityText("fld:user\x00" + truncateUTF8Bytes(clean, 512))
			}
		}
		if meta, ok := payload["metadata"].(map[string]any); ok {
			if uid, ok := meta["user_id"].(string); ok {
				if clean := strings.TrimSpace(uid); clean != "" {
					return hashAffinityText("meta:user_id\x00" + truncateUTF8Bytes(clean, 512))
				}
			}
		}
	}
	return ""
}

// buildPayloadPrefixFingerprint 为 system/developer（含 Anthropic 顶层 system）与首轮有文本 user 分配独立字节预算，
// 并使用长度前缀与 NUL（\x00）安全分隔，彻底消除超 4KB 长系统提示词吞掉首轮提问及跨消息换行伪造撞键问题。
func buildPayloadPrefixFingerprint(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	var sysBuf strings.Builder
	var userBuf strings.Builder

	appendSegment := func(dst *strings.Builder, maxBudget int, role, text string) {
		if text == "" || dst.Len() >= maxBudget {
			return
		}
		// 预留角色与分隔符前缀，将剩余预算留给正文文本。
		headerOverhead := len(role) + 12
		remain := maxBudget - dst.Len() - headerOverhead
		if remain <= 0 {
			return
		}
		cut := truncateUTF8Bytes(text, remain)
		if cut == "" {
			return
		}
		dst.WriteString(role)
		dst.WriteByte('\x00')
		dst.WriteString(strconv.Itoa(len(cut)))
		dst.WriteByte('\x00')
		dst.WriteString(cut)
		dst.WriteByte('\x00')
	}

	// 1. 识别 Anthropic /v1/messages 顶层 system 字段（兼容字符串与内容块数组）。
	if topSys, exists := payload["system"]; exists && topSys != nil {
		if txt := extractAffinityMessageText(topSys, maxAffinitySystemBytes); txt != "" {
			appendSegment(&sysBuf, maxAffinitySystemBytes, "system", txt)
		}
	}

	// 2. 遍历 messages：收集系统/开发者提示词（独立 2048B 预算）与首条含文本 user 消息（独立 2048B 预算）。
	if msgs, ok := payload["messages"].([]any); ok && len(msgs) > 0 {
		pickedUser := false
		for _, item := range msgs {
			if pickedUser && sysBuf.Len() >= maxAffinitySystemBytes {
				break
			}
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(stringField(m["role"])))
			switch role {
			case "system", "developer":
				if sysBuf.Len() >= maxAffinitySystemBytes {
					continue
				}
				txt := extractAffinityMessageText(m["content"], maxAffinitySystemBytes)
				appendSegment(&sysBuf, maxAffinitySystemBytes, role, txt)
			case "user":
				if pickedUser {
					continue
				}
				// 仅在提取到非空文本时置位 pickedUser，避免纯图片首轮 user 吞掉后续首条文本消息区分度。
				txt := extractAffinityMessageText(m["content"], maxAffinityUserBytes)
				if txt == "" {
					continue
				}
				pickedUser = true
				appendSegment(&userBuf, maxAffinityUserBytes, "user", txt)
			}
		}
	}

	if sysBuf.Len() == 0 && userBuf.Len() == 0 {
		return ""
	}
	var out strings.Builder
	out.Grow(sysBuf.Len() + userBuf.Len() + 16)
	out.WriteString("S:")
	out.WriteString(strconv.Itoa(sysBuf.Len()))
	out.WriteByte('\x00')
	out.WriteString(sysBuf.String())
	out.WriteString("U:")
	out.WriteString(strconv.Itoa(userBuf.Len()))
	out.WriteByte('\x00')
	out.WriteString(userBuf.String())
	return out.String()
}

func buildMessagesPrefixFingerprint(rawMsgs any) string {
	return buildPayloadPrefixFingerprint(map[string]any{"messages": rawMsgs})
}

func extractAffinityMessageText(content any, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	switch v := content.(type) {
	case string:
		return truncateUTF8Bytes(strings.TrimSpace(v), maxBytes)
	case []any:
		var b strings.Builder
		for _, part := range v {
			if b.Len() >= maxBytes {
				break
			}
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := pm["text"].(string); ok {
				if clean := strings.TrimSpace(txt); clean != "" {
					if b.Len() > 0 {
						b.WriteByte(' ')
					}
					remain := maxBytes - b.Len()
					if remain <= 0 {
						break
					}
					b.WriteString(truncateUTF8Bytes(clean, remain))
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

func stringField(v any) string {
	s, _ := v.(string)
	return s
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	// 合法 UTF-8 单字符最多 4 字节，最多回退 3 个续字节（0x80..0xBF），防止遇非法连续续字节过度回退。
	backed := 0
	for cut > 0 && backed < 3 && (s[cut]&0xC0) == 0x80 {
		cut--
		backed++
	}
	return s[:cut]
}

func hashAffinityText(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

func rendezvousScore(affinityKey, nodeID string) uint64 {
	need := len(affinityKey) + 1 + len(nodeID)
	var stackBuf [192]byte
	var data []byte
	if need <= len(stackBuf) {
		data = stackBuf[:0]
	} else {
		data = make([]byte, 0, need)
	}
	data = append(data, affinityKey...)
	data = append(data, 0)
	data = append(data, nodeID...)
	sum := sha256.Sum256(data)
	return binary.BigEndian.Uint64(sum[:8])
}

type targetLoadSnapshot struct {
	target   RouteTarget
	inflight int64
	tieRank  int
}

// orderLeastInFlight 对候选节点做一次性并发快照并结合原子轮询游标打破平局（单次切片分配、单次排序），
// 确保相同并发数下均匀轮转、且并发排序期间绝不违反比较器严格弱序约束。
func (s *Service) orderLeastInFlight(targets []RouteTarget) []targetLoadSnapshot {
	n := len(targets)
	snaps := make([]targetLoadSnapshot, n)
	for i, t := range targets {
		snaps[i] = targetLoadSnapshot{
			target:   t,
			inflight: s.NodeInFlightCount(t.NodeID),
		}
	}
	if n <= 1 {
		return snaps
	}
	// 先按 NodeID 字典序确定稳定环序，再通过原子游标计算旋转秩，单次排序完成主序+平局轮转。
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].target.NodeID != snaps[j].target.NodeID {
			return snaps[i].target.NodeID < snaps[j].target.NodeID
		}
		return snaps[i].target.DeploymentID < snaps[j].target.DeploymentID
	})
	offset := int((s.rrCursor.Add(1) - 1) % uint64(n))
	for i := range snaps {
		rank := i - offset
		if rank < 0 {
			rank += n
		}
		snaps[i].tieRank = rank
	}
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].inflight != snaps[j].inflight {
			return snaps[i].inflight < snaps[j].inflight
		}
		return snaps[i].tieRank < snaps[j].tieRank
	})
	return snaps
}

// rotateTiedPrefix 在有序列表中仅对首段完全平局的候选节点按 rrCursor 轮转打散，避免同分新卡全压单卡。
func (s *Service) rotateTiedPrefix(out []RouteTarget, same func(a, b RouteTarget) bool) {
	if len(out) <= 1 {
		return
	}
	tiedEnd := 1
	for tiedEnd < len(out) && same(out[0], out[tiedEnd]) {
		tiedEnd++
	}
	if tiedEnd <= 1 {
		return
	}
	// 先按 NodeID 固定次序，再按全局轮询游标循环移位。
	head := out[:tiedEnd]
	sort.SliceStable(head, func(i, j int) bool { return head[i].NodeID < head[j].NodeID })
	offset := int((s.rrCursor.Add(1) - 1) % uint64(tiedEnd))
	if offset == 0 {
		return
	}
	rotated := make([]RouteTarget, tiedEnd)
	copy(rotated, head[offset:])
	copy(rotated[tiedEnd-offset:], head[:offset])
	copy(head, rotated)
}

// orderTargetsWithAffinity 执行含实时并发与缓存亲和在内的全部 7 种智能路由策略排序。
func (s *Service) orderTargetsWithAffinity(targets []RouteTarget, strategy, affinityKey string) []RouteTarget {
	out := append([]RouteTarget(nil), targets...)
	if len(out) <= 1 {
		return out
	}
	switch strategy {
	case "least_inflight":
		snaps := s.orderLeastInFlight(out)
		for i, sn := range snaps {
			out[i] = sn.target
		}
		return out
	case "cache_aware":
		snaps := s.orderLeastInFlight(out)
		minLoad := snaps[0].inflight
		cleanKey := strings.TrimSpace(affinityKey)
		top1Idx, top2Idx := -1, -1
		var top1Score, top2Score uint64
		betterScore := func(scoreA uint64, nodeA string, scoreB uint64, nodeB string) bool {
			return scoreA > scoreB || (scoreA == scoreB && nodeA < nodeB)
		}
		if cleanKey != "" {
			for i, sn := range snaps {
				score := rendezvousScore(cleanKey, sn.target.NodeID)
				if top1Idx == -1 || betterScore(score, sn.target.NodeID, top1Score, snaps[top1Idx].target.NodeID) {
					top2Idx, top2Score = top1Idx, top1Score
					top1Idx, top1Score = i, score
				} else if top2Idx == -1 || betterScore(score, sn.target.NodeID, top2Score, snaps[top2Idx].target.NodeID) {
					top2Idx, top2Score = i, score
				}
			}
		}
		// 1）优先粘住亲和主卡（Top-1）吃满前缀缓存；
		// 2）主卡并发差值 >= 溢出阈值时，优先溢出收敛到次优亲和备卡（Top-2），避免散射全池浪费显存与重复 Prefill；
		// 3）Top-1 与 Top-2 均拥堵时再落回最闲健康卡 snaps[0]。
		chosenIdx := -1
		if top1Idx >= 0 && snaps[top1Idx].inflight-minLoad < cacheAwareOverflowDelta {
			chosenIdx = top1Idx
		} else if top2Idx >= 0 && snaps[top2Idx].inflight-minLoad < cacheAwareOverflowDelta {
			chosenIdx = top2Idx
		}
		if chosenIdx > 0 {
			chosen := snaps[chosenIdx]
			copy(snaps[1:chosenIdx+1], snaps[0:chosenIdx])
			snaps[0] = chosen
		}
		for i, sn := range snaps {
			out[i] = sn.target
		}
		return out
	case "round_robin":
		sort.SliceStable(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
		offset := int((s.rrCursor.Add(1) - 1) % uint64(len(out)))
		rotated := append(out[offset:], out[:offset]...)
		return rotated
	case "lowest_cost":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].CUPerHour != out[j].CUPerHour {
				return out[i].CUPerHour < out[j].CUPerHour
			}
			return out[i].AvgLatencyMS < out[j].AvgLatencyMS
		})
		s.rotateTiedPrefix(out, func(a, b RouteTarget) bool {
			return a.CUPerHour == b.CUPerHour && a.AvgLatencyMS == b.AvgLatencyMS
		})
	case "highest_balance":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].AccountBalance != out[j].AccountBalance {
				return out[i].AccountBalance > out[j].AccountBalance
			}
			return out[i].AvgLatencyMS < out[j].AvgLatencyMS
		})
		s.rotateTiedPrefix(out, func(a, b RouteTarget) bool {
			return a.AccountBalance == b.AccountBalance && a.AvgLatencyMS == b.AvgLatencyMS
		})
	case "failover":
		// 保持按最新部署先后顺序作为主备队列。
		return out
	default: // lowest_latency
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].AvgLatencyMS != out[j].AvgLatencyMS {
				return out[i].AvgLatencyMS < out[j].AvgLatencyMS
			}
			return out[i].CUPerHour < out[j].CUPerHour
		})
		s.rotateTiedPrefix(out, func(a, b RouteTarget) bool {
			return a.AvgLatencyMS == b.AvgLatencyMS && a.CUPerHour == b.CUPerHour
		})
	}
	return out
}
