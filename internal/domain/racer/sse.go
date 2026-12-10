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

		flusher, canFlush := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		replayCount := parseQueryInt(req.URL.Query().Get("replay"), 10, 0, 80)
		onceOnly := strings.EqualFold(strings.TrimSpace(req.URL.Query().Get("once")), "true") ||
			strings.TrimSpace(req.URL.Query().Get("once")) == "1"

		// 发送就绪帧通知前端已接入实时事件通道。
		readyPayload, _ := json.Marshal(map[string]any{
			"type":      "stream_ready",
			"message":   "已建立星穹算力台并发抢卡实时事件流",
			"timestamp": core.UTCNowISO(),
		})
		writeSSEFrame(w, "ready", readyPayload)
		if canFlush {
			flusher.Flush()
		}

		// 回放最近事件，确保刚连入页面也能看到最新抢卡上下文。
		for _, ev := range svc.RecentEvents(replayCount) {
			if raw, err := json.Marshal(ev); err == nil {
				writeSSEFrame(w, "racer", raw)
			}
		}
		if canFlush {
			flusher.Flush()
		}
		if onceOnly || svc.bus == nil {
			return
		}

		ctx := req.Context()
		ch, unsub := svc.bus.Subscribe(ctx, TopicRacerEvents)
		defer unsub()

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
				writeSSEFrame(w, "shutdown", shutdownPayload)
				if canFlush {
					flusher.Flush()
				}
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				writeSSEFrame(w, "racer", ev.Payload)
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

func writeSSEFrame(w http.ResponseWriter, eventName string, data []byte) {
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
