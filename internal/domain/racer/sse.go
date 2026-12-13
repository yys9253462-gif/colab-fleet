// 本文件在 chi 路由器上挂载零缓冲 SSE 实时事件流端点 GET /api/racer/stream，支持一次性 nxt_ 流票据与 Bearer 鉴权。
package racer

import (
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

		// 先注册事件总线订阅，再读取历史回放并按单调序号去重游标衔接，彻底消除回放与订阅窗口间的漏消息竞态。
		var (
			ch    <-chan bus.Event
			unsub func()
		)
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

		// 严格按当前运行模式回放历史事件，记录已发最大序号供实时流去重衔接，并下发标准 SSE id 字段支持断点续传。
		sentMaxSeq := lastEventID
		for _, ev := range svc.RecentEventsSince(streamMode, lastEventID, replayCount) {
			if raw, err := json.Marshal(ev); err == nil {
				writeSSEEventFrame(w, "racer", ev.Seq, raw)
				if ev.Seq > sentMaxSeq {
					sentMaxSeq = ev.Seq
				}
			}
		}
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
					if parsed.Seq > 0 && parsed.Seq <= sentMaxSeq {
						continue
					}
					if parsed.Seq > sentMaxSeq {
						sentMaxSeq = parsed.Seq
					}
					writeSSEEventFrame(w, "racer", parsed.Seq, ev.Payload)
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
