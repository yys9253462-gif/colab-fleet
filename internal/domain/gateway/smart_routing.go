// 包 gateway 的实时在途并发计数与前缀缓存亲和（忙时自动溢出）智能分流实现。
package gateway

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
)

// cacheAwareOverflowDelta 定义「缓存亲和」触发忙时溢出的并发差阈值：
// 当亲和卡实时在途请求数比池中最闲健康卡多出 >= 2 时，自动溢出到最闲卡，防止长任务排队拖垮首字延迟。
const cacheAwareOverflowDelta int64 = 2

// maxAffinityPrefixBytes 限制参与对话前缀指纹哈希的最大字节数，避免超大请求体增加 CPU 开销。
const maxAffinityPrefixBytes = 4096

// beginNodeInFlight 将指定节点的实时在途请求数原子 +1，并返回幂等释放函数。
// 必须配合 defer release() 使用，确保流式结束、出错或客户端取消时计数严格归零。
func (s *Service) beginNodeInFlight(nodeID string) func() {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return func() {}
	}
	counter := s.inFlightCounter(cleanID)
	counter.Add(1)
	var released atomic.Bool
	return func() {
		if released.CompareAndSwap(false, true) {
			counter.Add(-1)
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
	if n := raw.(*atomic.Int64).Load(); n > 0 {
		return n
	}
	return 0
}

func (s *Service) inFlightCounter(nodeID string) *atomic.Int64 {
	if raw, ok := s.inflight.Load(nodeID); ok {
		return raw.(*atomic.Int64)
	}
	fresh := &atomic.Int64{}
	actual, _ := s.inflight.LoadOrStore(nodeID, fresh)
	return actual.(*atomic.Int64)
}

// extractChatAffinityKey 从请求头与对话载荷中提取稳定的哈希亲和键（零明文留存，不落库不打日志）。
// 优先级：显式会话/缓存头 -> prompt_cache_key / user / metadata.user_id -> 系统提示词与首轮用户消息前缀指纹。
func extractChatAffinityKey(headers http.Header, payload map[string]any) string {
	if headers != nil {
		for _, h := range []string{"X-Session-Id", "X-Nexus-Session", "X-Conversation-Id"} {
			if val := strings.TrimSpace(headers.Get(h)); val != "" {
				return hashAffinityText("hdr:" + h + ":" + truncateUTF8Bytes(val, 512))
			}
		}
	}
	if payload != nil {
		for _, field := range []string{"prompt_cache_key", "user"} {
			if val, ok := payload[field].(string); ok {
				if clean := strings.TrimSpace(val); clean != "" {
					return hashAffinityText("fld:" + field + ":" + truncateUTF8Bytes(clean, 512))
				}
			}
		}
		if meta, ok := payload["metadata"].(map[string]any); ok {
			if uid, ok := meta["user_id"].(string); ok {
				if clean := strings.TrimSpace(uid); clean != "" {
					return hashAffinityText("meta:user_id:" + truncateUTF8Bytes(clean, 512))
				}
			}
		}
		if fp := buildMessagesPrefixFingerprint(payload["messages"]); fp != "" {
			return hashAffinityText("msg:" + fp)
		}
	}
	return ""
}

func buildMessagesPrefixFingerprint(rawMsgs any) string {
	msgs, ok := rawMsgs.([]any)
	if !ok || len(msgs) == 0 {
		return ""
	}
	var b strings.Builder
	pickedUser := false
	for _, item := range msgs {
		if b.Len() >= maxAffinityPrefixBytes {
			break
		}
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(stringField(m["role"])))
		if role != "system" && role != "developer" && role != "user" {
			continue
		}
		if role == "user" {
			if pickedUser {
				break
			}
			pickedUser = true
		}
		txt := extractAffinityMessageText(m["content"])
		if txt == "" {
			continue
		}
		b.WriteString(role)
		b.WriteByte(':')
		remain := maxAffinityPrefixBytes - b.Len()
		if remain <= 0 {
			break
		}
		b.WriteString(truncateUTF8Bytes(txt, remain))
		b.WriteByte('\n')
		if pickedUser {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func extractAffinityMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var b strings.Builder
		for _, part := range v {
			if b.Len() >= maxAffinityPrefixBytes {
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
					b.WriteString(truncateUTF8Bytes(clean, maxAffinityPrefixBytes-b.Len()))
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
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func hashAffinityText(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

func rendezvousScore(affinityKey, nodeID string) uint64 {
	sum := sha256.Sum256([]byte(affinityKey + "\x00" + nodeID))
	return binary.BigEndian.Uint64(sum[:8])
}

type targetLoadSnapshot struct {
	target   RouteTarget
	inflight int64
}

// orderLeastInFlight 对候选节点做一次性并发快照并结合原子轮询游标打破平局，
// 确保相同并发数下均匀轮转、且并发排序期间绝不违反比较器严格弱序约束。
func (s *Service) orderLeastInFlight(targets []RouteTarget) []targetLoadSnapshot {
	base := append([]RouteTarget(nil), targets...)
	sort.SliceStable(base, func(i, j int) bool { return base[i].NodeID < base[j].NodeID })
	offset := int((s.rrCursor.Add(1) - 1) % uint64(len(base)))
	rotated := make([]RouteTarget, len(base))
	copy(rotated, base[offset:])
	copy(rotated[len(base)-offset:], base[:offset])

	snaps := make([]targetLoadSnapshot, len(rotated))
	for i, t := range rotated {
		snaps[i] = targetLoadSnapshot{
			target:   t,
			inflight: s.NodeInFlightCount(t.NodeID),
		}
	}
	sort.SliceStable(snaps, func(i, j int) bool {
		return snaps[i].inflight < snaps[j].inflight
	})
	return snaps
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
		preferredIdx := -1
		if cleanKey != "" {
			var bestScore uint64
			for i, sn := range snaps {
				score := rendezvousScore(cleanKey, sn.target.NodeID)
				if preferredIdx == -1 || score > bestScore || (score == bestScore && sn.target.NodeID < snaps[preferredIdx].target.NodeID) {
					bestScore = score
					preferredIdx = i
				}
			}
		}
		// 仅当亲和卡并发差值 < 溢出阈值时优先粘住吃满前缀缓存；拥堵明显时自动溢出至最闲健康卡。
		if preferredIdx > 0 && snaps[preferredIdx].inflight-minLoad < cacheAwareOverflowDelta {
			chosen := snaps[preferredIdx]
			copy(snaps[1:preferredIdx+1], snaps[0:preferredIdx])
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
	case "highest_balance":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].AccountBalance != out[j].AccountBalance {
				return out[i].AccountBalance > out[j].AccountBalance
			}
			return out[i].AvgLatencyMS < out[j].AvgLatencyMS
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
	}
	return out
}
