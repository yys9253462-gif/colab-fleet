// 本文件在 chi 路由器上挂载零缓冲 SSE 实时事件流端点 GET /api/racer/stream，支持一次性 nxt_ 流票据与 Bearer 鉴权。
package racer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

// MountSSE 在 chi 路由上挂载 GET /api/racer/stream 实时服务器推送事件（SSE）端点。
func MountSSE(r chi.Router, svc *Service, authSvc *auth.Service) {
	r.Get("/api/racer/stream", func(w http.ResponseWriter, req *http.Request) {
		if !verifyStreamAuth(req, authSvc) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"实时流凭证无效、已过期或已被消费，请重新签发流票据或登录后重试"}`))
			return
		}
		if svc.IsShuttingDown() {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"服务正在停机排水，请稍后重新连接"}`))
			return
		}

		ctx := req.Context()
		streamMode := resolveStreamMode(req, svc)
		lastEventID := parseLastEventID(req)
		replayCount := parseQueryInt(req.URL.Query().Get("replay"), 10, 0, 80)
		onceOnly := strings.EqualFold(strings.TrimSpace(req.URL.Query().Get("once")), "true") ||
			strings.TrimSpace(req.URL.Query().Get("once")) == "1"

		flusher, canFlush := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		// 先注册事件总线订阅，再读取历史回放并按来源进行去重，彻底消除回放与订阅窗口间的漏消息竞态。
		var (
			ch    <-chan bus.Event
			unsub func()
		)
		svc.mu.RLock()
		beforeSubscribe := svc.eventSeq
		svc.mu.RUnlock()
		if !onceOnly && svc.bus != nil {
			ch, unsub = svc.bus.Subscribe(ctx, TopicRacerEvents)
			defer unsub()
		}

		// 发送就绪帧通知前端已接入实时事件通道。
		readyPayload, _ := json.Marshal(map[string]any{
			"type":      "stream_ready",
			"mode":      streamMode,
			"message":   "已建立星穹算力台并发抢卡实时事件流",
			"timestamp": core.UTCNowISO(),
		})
		writeSSEEventFrame(w, "ready", 0, readyPayload)
		if canFlush {
			flusher.Flush()
		}

		// 断点只在本实例、同一模式的回放缓冲中有效。切换实例或重启后，
		// 即使客户端仍带有旧的较大游标，也按正常的首次连接处理。
		history := svc.RecentEventsForMode(streamMode, DefaultReplayBufferSize)
		start := max(0, len(history)-replayCount)
		cursor := beforeSubscribe
		for i, ev := range history {
			if ev.Seq == lastEventID && lastEventID > 0 {
				start = i + 1
				cursor = lastEventID
				break
			}
		}
		sendLocal := func(ev RacerLogEntry) {
			if raw, err := json.Marshal(ev); err == nil {
				writeSSEEventFrame(w, "racer", ev.Seq, raw)
				cursor = ev.Seq
			}
		}
		for _, ev := range history[start:] {
			sendLocal(ev)
		}
		var peers peerEventWindow
		if canFlush {
			flusher.Flush()
		}
		if onceOnly || ch == nil {
			return
		}

		heartbeat := time.NewTicker(15 * time.Second)
		defer heartbeat.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-svc.ShutdownCh():
				shutdownPayload, _ := json.Marshal(map[string]any{
					"type":      "server_shutdown",
					"message":   "服务端正在平滑重启或关闭，实时事件流已安全断开",
					"timestamp": core.UTCNowISO(),
				})
				writeSSEEventFrame(w, "shutdown", 0, shutdownPayload)
				if canFlush {
					flusher.Flush()
				}
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				var parsed RacerLogEntry
				if err := json.Unmarshal(ev.Payload, &parsed); err == nil {
					if parsed.Mode != "" && !strings.EqualFold(parsed.Mode, streamMode) {
						continue
					}
					if parsed.EventSource != "" && parsed.EventSource == svc.eventSource && parsed.Seq > 0 {
						if parsed.Seq <= cursor {
							continue
						}
						// 本机先登记到回放区再发布。若并发发布乱序，先补齐本机
						// 游标后的较早事件，防止游标提前越过尚未下发的消息。
						if cursor > 0 && parsed.Seq > cursor+1 {
							for _, earlier := range svc.RecentEventsSince(streamMode, cursor, 0) {
								if earlier.Seq >= parsed.Seq {
									break
								}
								sendLocal(earlier)
							}
						}
						sendLocal(parsed)
					} else {
						if peers.duplicate(parsed) {
							continue
						}
						// 外部事件不推进本机回放游标，浏览器保留最近的本机 id。
						writeSSEEventFrame(w, "racer", 0, ev.Payload)
					}
				} else {
					writeSSEEventFrame(w, "racer", 0, ev.Payload)
				}
				if canFlush {
					flusher.Flush()
				}
			case <-heartbeat.C:
				_, _ = fmt.Fprint(w, ": keepalive\n\n")
				if canFlush {
					flusher.Flush()
				}
			}
		}
	})
}

func resolveStreamMode(req *http.Request, svc *Service) string {
	requested := strings.ToLower(strings.TrimSpace(req.URL.Query().Get("mode")))
	if requested == string(core.ModeLive) || requested == string(core.ModeSimulation) {
		return requested
	}
	if svc != nil && svc.store != nil {
		return string(core.ResolveRuntimeMode(req.Context(), svc.store.Reader(), svc.mode))
	}
	if svc != nil {
		return normalizeEventMode("", svc.mode)
	}
	return string(core.ModeLive)
}

func parseLastEventID(req *http.Request) int64 {
	raw := strings.TrimSpace(req.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(req.URL.Query().Get("last_event_id"))
	}
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func verifyStreamAuth(req *http.Request, authSvc *auth.Service) bool {
	if authSvc == nil {
		return false
	}
	// 第一优先：一次性短时流票据（nxt_ 前缀），单次消费即销毁，严防 URL 日志泄露长效令牌。
	if ticket := strings.TrimSpace(req.URL.Query().Get("ticket")); ticket != "" {
		return authSvc.ConsumeStreamTicket(req.Context(), ticket, "racer_sse")
	}
	// 第二优先：标准 Authorization: Bearer 令牌（严禁通过 ?token= 查询参数透传长效令牌防明文落入访问日志）。
	if bearer := auth.ExtractBearerToken(req.Header.Get("Authorization")); bearer != "" {
		ok, err := authSvc.VerifySession(req.Context(), bearer)
		return err == nil && ok
	}
	return false
}

func writeSSEEventFrame(w http.ResponseWriter, eventName string, eventID int64, data []byte) {
	if eventID > 0 {
		_, _ = fmt.Fprintf(w, "id: %d\n", eventID)
	}
	if eventName != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", eventName)
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
}

func parseQueryInt(raw string, fallback, minVal, maxVal int) int {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return fallback
	}
	val, err := strconv.Atoi(clean)
	if err != nil {
		return fallback
	}
	if val < minVal {
		return minVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

// 只记录订阅窗口内的精确事件，不能拿较大的序号过滤另一实例或同源迟到的消息。
// 有界环形表同时限制来源数量和乱序缓存，旧版缺少来源时以完整事件区分。
type peerEventWindow struct {
	seen map[[32]byte]bool
	ring [2 * DefaultReplayBufferSize][32]byte
	next int
}

func (w *peerEventWindow) duplicate(ev RacerLogEntry) bool {
	if ev.Seq <= 0 {
		return false
	}
	var key [32]byte
	if ev.EventSource != "" {
		key = sha256.Sum256([]byte(ev.EventSource + ":" + strconv.FormatInt(ev.Seq, 10)))
	} else {
		raw, _ := json.Marshal(ev)
		key = sha256.Sum256(raw)
	}
	if w.seen[key] {
		return true
	}
	if w.seen == nil {
		w.seen = make(map[[32]byte]bool)
	}
	delete(w.seen, w.ring[w.next])
	w.seen[key] = true
	w.ring[w.next] = key
	w.next = (w.next + 1) % len(w.ring)
	return false
}
