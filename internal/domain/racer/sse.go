// 本文件在 chi 路由器上挂载零缓冲 SSE 实时事件流端点 GET /api/racer/stream，支持一次性 nxt_ 流票据与 Bearer 鉴权、
// 周期会话复核、主动踢出断连、单会话与全局并发流限流、纪元游标续传及跨副本安全去重。
package racer

import (
	"context"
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
		sessionHash, authed, storeErr := verifyStreamAuth(req, authSvc)
		if storeErr != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"实时流凭证校验暂不可用，请稍后重试"}`))
			return
		}
		if !authed {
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
		// 严格先过单会话与全局并发连接上限，超限立即返回 429 且绝不订阅总线，防止连接与 Redis 订阅耗尽。
		stream, allowed, limitDetail := svc.acquireSSEStream(sessionHash)
		if !allowed {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			errBody, _ := json.Marshal(map[string]string{"detail": limitDetail})
			_, _ = w.Write(errBody)
			return
		}
		defer svc.releaseSSEStream(stream.id)

		ctx := req.Context()
		streamMode := resolveStreamMode(req, svc)
		lastEpoch, lastMode, lastEventID := parseLastEventCursor(req)
		rawReplay := strings.TrimSpace(req.URL.Query().Get("replay"))
		hasExplicitReplay := rawReplay != ""
		replayCount := parseQueryInt(rawReplay, 10, 0, DefaultReplayBufferSize)
		onceOnly := strings.EqualFold(strings.TrimSpace(req.URL.Query().Get("once")), "true") ||
			strings.TrimSpace(req.URL.Query().Get("once")) == "1"

		// 先注册事件总线订阅并确认就绪，再在单次读锁内原子捕获全部序号元数据与历史缓冲，
		// 并在写出 200 响应头与 ready 帧前完成断档与回放计算，彻底消除并发滚动覆盖漏发 gap 与漏消息窗口。
		var (
			ch    <-chan bus.Event
			unsub func()
		)
		if !onceOnly && svc.bus != nil {
			var subErr error
			ch, unsub, subErr = bus.SubscribeReady(ctx, svc.bus, TopicRacerEvents)
			if subErr != nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"detail":"实时事件流订阅失败，请稍后重试"}`))
				return
			}
			defer unsub()
		}

		svc.mu.RLock()
		beforeSubscribe := svc.eventSeq
		seqBase := svc.eventSeqBase
		localSource := svc.eventSource
		clearedSeq := svc.lastClearedSeqByMode[streamMode]
		evictedSeq := svc.evictedSeqByMode[streamMode]
		lastModeSeq := svc.lastSeqByMode[streamMode]
		history := svc.recentEventsForModeLocked(streamMode, DefaultReplayBufferSize)
		svc.mu.RUnlock()

		// 断点续传仅在本实例同一纪元与同一模式的回放缓冲中有效；
		// 遇到异纪元/重启/异副本旧游标时绝不污染本地 cursor，防止静默丢弃后续新事件。
		cursor := beforeSubscribe
		var replaySlice []RacerLogEntry
		var gapOldestSeq int64
		emitGap := false

		sameMode := lastMode == "" || strings.EqualFold(lastMode, streamMode)
		sameEpoch := lastEventID > 0 && sameMode && (lastEpoch == "" || lastEpoch == localSource)
		matchedIdx := -1
		if sameEpoch {
			for i, ev := range history {
				if ev.Seq == lastEventID && (ev.EventSource == "" || ev.EventSource == localSource) {
					matchedIdx = i
					break
				}
			}
		}

		switch {
		case matchedIdx >= 0:
			// 精确命中本实例断点，仅续传其后的事件；若客户端显式指定 replay，则严格遵守上限约束。
			cursor = lastEventID
			delta := history[matchedIdx+1:]
			if hasExplicitReplay {
				if replayCount == 0 {
					delta = nil
					cursor = beforeSubscribe
					if len(history) > 0 && history[len(history)-1].Seq > cursor {
						cursor = history[len(history)-1].Seq
					}
				} else if len(delta) > replayCount {
					emitGap = true
					gapOldestSeq = delta[len(delta)-replayCount].Seq
					delta = delta[len(delta)-replayCount:]
				}
			}
			replaySlice = delta
		case sameEpoch && lastEventID > seqBase && lastEventID <= beforeSubscribe:
			// 游标属于本实例本次启动，但未能命中本模式缓冲：
			// 1. 仅当本模式自身发生过环形覆盖且挤出序号 >= lastEventID（且非清空历史导致）时才下发断档 gap，
			//    避免跨模式携带上一模式较早序号时误报 resync_required；
			// 2. 若本模式在 lastEventID 之后清空过历史，仅回放其后的新增事件；
			// 3. 若游标不属于本模式最新已读（例如携带另一模式等于 beforeSubscribe 的序号），正常回放本模式历史，不得跳过。
			switch {
			case evictedSeq >= lastEventID && clearedSeq < lastEventID:
				emitGap = true
				if len(history) > 0 {
					gapOldestSeq = history[0].Seq
				}
				if replayCount > 0 && len(history) > 0 {
					start := max(0, len(history)-replayCount)
					replaySlice = history[start:]
				}
			case clearedSeq >= lastEventID:
				// 若清空历史之后再次发生环形覆盖（evictedSeq > clearedSeq），或清空后新增事件超过客户端 replay 窗口，
				// 同纪元重连均存在已流失未回放事件，必须下发 gap 断档通知。
				if evictedSeq > clearedSeq {
					emitGap = true
					if len(history) > 0 {
						gapOldestSeq = history[0].Seq
					}
				}
				if replayCount > 0 && len(history) > 0 {
					var newer []RacerLogEntry
					for _, ev := range history {
						if ev.Seq > lastEventID {
							newer = append(newer, ev)
						}
					}
					if len(newer) > replayCount {
						emitGap = true
						newer = newer[len(newer)-replayCount:]
					}
					if emitGap && len(newer) > 0 {
						gapOldestSeq = newer[0].Seq
					}
					replaySlice = newer
				}
			default:
				if replayCount > 0 && len(history) > 0 && lastEventID != lastModeSeq {
					start := max(0, len(history)-replayCount)
					replaySlice = history[start:]
				}
			}
		default:
			// 首次连接、跨模式游标、重启后带旧实例游标或携带异纪元游标：按首次连接回放最近 replayCount 条，绝不沿用外部游标屏蔽新事件。
			if replayCount > 0 && len(history) > 0 {
				start := max(0, len(history)-replayCount)
				replaySlice = history[start:]
			} else if replayCount == 0 && len(history) > 0 && history[len(history)-1].Seq > cursor {
				cursor = history[len(history)-1].Seq
			}
		}

		flusher, canFlush := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		// 发送就绪帧通知前端已接入实时事件通道（附带当前实例来源纪元标识）。
		readyPayload, _ := json.Marshal(map[string]any{
			"type":         "stream_ready",
			"mode":         streamMode,
			"event_source": localSource,
			"message":      "已建立星穹算力台并发抢卡实时事件流",
			"timestamp":    core.UTCNowISO(),
		})
		if err := writeSSEEventFrame(w, "ready", 0, readyPayload); err != nil {
			return
		}
		if canFlush {
			flusher.Flush()
		}

		if emitGap {
			gapPayload, _ := json.Marshal(map[string]any{
				"type":            "resync_required",
				"mode":            streamMode,
				"last_event_id":   lastEventID,
				"oldest_seq":      gapOldestSeq,
				"message":         "断线期间实时事件缓冲已滚动覆盖，部分历史日志存在断档，请刷新任务详情补拉完整日志",
				"resync_required": true,
				"timestamp":       core.UTCNowISO(),
			})
			if err := writeSSEEventFrame(w, "gap", 0, gapPayload); err != nil {
				return
			}
		}

		sendLocal := func(ev RacerLogEntry) error {
			raw, err := json.Marshal(ev)
			if err != nil {
				return nil
			}
			if err := writeSSEEventFrame(w, "racer", ev.Seq, raw); err != nil {
				return err
			}
			if ev.Seq > cursor {
				cursor = ev.Seq
			}
			return nil
		}
		for _, ev := range replaySlice {
			if err := sendLocal(ev); err != nil {
				return
			}
		}
		var peers peerEventWindow
		if canFlush {
			flusher.Flush()
		}
		if onceOnly || ch == nil {
			return
		}

		heartbeat := time.NewTicker(svc.sseHeartbeatPeriod())
		defer heartbeat.Stop()

		sendRevokedAndClose := func() {
			revokedPayload, _ := json.Marshal(map[string]any{
				"type":      "session_revoked",
				"message":   "登录会话已失效、注销或密码已修改，实时事件流已安全断开",
				"timestamp": core.UTCNowISO(),
			})
			writeSSEEventFrame(w, "session_revoked", 0, revokedPayload)
			if canFlush {
				flusher.Flush()
			}
		}

		consecutiveAuthErrs := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-stream.revokeCh:
				sendRevokedAndClose()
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
				if err := json.Unmarshal(ev.Payload, &parsed); err != nil {
					// 拒绝透传非结构化脏载荷，避免绕过运行模式隔离。
					continue
				}
				evMode := resolveIncomingEventMode(ctx, svc, parsed)
				if !strings.EqualFold(evMode, streamMode) {
					continue
				}
				if parsed.EventSource != "" && parsed.EventSource == localSource && parsed.Seq > 0 {
					if parsed.Seq <= cursor {
						continue
					}
					// 本机先登记到回放区再发布。若并发发布乱序，先补齐本机
					// 游标后的较早事件，防止游标提前越过尚未下发的消息；若缓冲已被挤出造成断档，补发 gap 提醒刷新。
					if cursor > 0 && parsed.Seq > cursor+1 {
						earlierList := svc.RecentEventsSince(streamMode, cursor, DefaultReplayBufferSize)
						svc.mu.RLock()
						curEvicted := svc.evictedSeqByMode[streamMode]
						svc.mu.RUnlock()
						if curEvicted > cursor && (len(earlierList) == 0 || earlierList[0].Seq > cursor+1) {
							oldest := parsed.Seq
							if len(earlierList) > 0 && earlierList[0].Seq < oldest {
								oldest = earlierList[0].Seq
							}
							gapPayload, _ := json.Marshal(map[string]any{
								"type":            "resync_required",
								"mode":            streamMode,
								"last_event_id":   cursor,
								"oldest_seq":      oldest,
								"message":         "高并发期间部分中间事件已滚出回放缓冲，请刷新任务详情补拉完整日志",
								"resync_required": true,
								"timestamp":       core.UTCNowISO(),
							})
							if err := writeSSEEventFrame(w, "gap", 0, gapPayload); err != nil {
								return
							}
						}
						for _, earlier := range earlierList {
							if earlier.Seq >= parsed.Seq {
								break
							}
							if err := sendLocal(earlier); err != nil {
								return
							}
						}
					}
					if err := sendLocal(parsed); err != nil {
						return
					}
				} else {
					if peers.duplicate(parsed) {
						continue
					}
					// 外部副本或旧版无来源事件不与本机 cursor 比较，也不推进本机 id，防止异副本低序号事件被吞掉；
					// 若原始载荷含换行字符则用紧凑 JSON 重新编码，避免破坏 SSE 帧边界。
					payload := ev.Payload
					if strings.ContainsAny(string(payload), "\r\n") {
						if compact, mErr := json.Marshal(parsed); mErr == nil {
							payload = compact
						}
					}
					if err := writeSSEEventFrame(w, "racer", 0, payload); err != nil {
						return
					}
				}
				if canFlush {
					flusher.Flush()
				}
			case <-heartbeat.C:
				valid, checkErr := validateStreamSession(ctx, svc, authSvc, sessionHash)
				if checkErr != nil {
					consecutiveAuthErrs++
					if consecutiveAuthErrs >= 2 {
						// 连续两次存储只读故障无法确认会话状态时仅主动断开连接，触发客户端按退避重连重新鉴权，
						// 绝不下发 session_revoked，避免短暂数据库异常误清除有效管理员登录态。
						return
					}
				} else {
					consecutiveAuthErrs = 0
					if !valid {
						sendRevokedAndClose()
						return
					}
				}
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				if canFlush {
					flusher.Flush()
				}
			}
		}
	})
}

func resolveIncomingEventMode(ctx context.Context, svc *Service, ev RacerLogEntry) string {
	raw := strings.ToLower(strings.TrimSpace(ev.Mode))
	if raw == string(core.ModeLive) || raw == string(core.ModeSimulation) {
		return raw
	}
	if svc != nil {
		if tid := strings.TrimSpace(ev.TaskID); tid != "" {
			svc.mu.RLock()
			if run := svc.activeLogs[tid]; run != nil && run.mode != "" {
				m := run.mode
				svc.mu.RUnlock()
				return normalizeEventMode(m, svc.mode)
			}
			svc.mu.RUnlock()
			if svc.store != nil {
				var dbMode string
				qCtx, cancel := context.WithTimeout(ctx, time.Second)
				err := svc.store.Reader().QueryRowContext(qCtx, `SELECT mode FROM racer_tasks WHERE id = ? LIMIT 1`, tid).Scan(&dbMode)
				cancel()
				if err == nil && strings.TrimSpace(dbMode) != "" {
					return normalizeEventMode(dbMode, svc.mode)
				}
			}
		}
		return normalizeEventMode("", svc.mode)
	}
	return string(core.ModeLive)
}

func validateStreamSession(ctx context.Context, svc *Service, authSvc *auth.Service, sessionHash string) (bool, error) {
	if strings.TrimSpace(sessionHash) == "" {
		return false, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if svc != nil {
		svc.mu.RLock()
		validator := svc.sessionValidator
		svc.mu.RUnlock()
		if validator != nil {
			return validator(checkCtx, sessionHash), nil
		}
	}
	if authSvc == nil {
		return false, nil
	}
	return authSvc.VerifySessionHash(checkCtx, sessionHash)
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

// parseLastEventCursor 同时兼容纯数值 <seq>、<mode>:<seq>、<epoch>:<seq> 与带模式标识的 <epoch>:<mode>:<seq> 游标。
func parseLastEventCursor(req *http.Request) (string, string, int64) {
	raw := strings.TrimSpace(req.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(req.URL.Query().Get("last_event_id"))
	}
	if raw == "" {
		return "", "", 0
	}
	if idx := strings.LastIndex(raw, ":"); idx >= 0 {
		prefix := strings.TrimSpace(raw[:idx])
		seqRaw := strings.TrimSpace(raw[idx+1:])
		if prefix == "" || seqRaw == "" {
			return "", "", 0
		}
		v, err := strconv.ParseInt(seqRaw, 10, 64)
		if err != nil || v <= 0 {
			return "", "", 0
		}
		if lower := strings.ToLower(prefix); lower == string(core.ModeLive) || lower == string(core.ModeSimulation) {
			return "", lower, v
		}
		if sep := strings.LastIndex(prefix, ":"); sep >= 0 {
			maybeEpoch := strings.TrimSpace(prefix[:sep])
			maybeMode := strings.ToLower(strings.TrimSpace(prefix[sep+1:]))
			if maybeEpoch != "" && (maybeMode == string(core.ModeLive) || maybeMode == string(core.ModeSimulation)) {
				return maybeEpoch, maybeMode, v
			}
		}
		return prefix, "", v
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return "", "", 0
	}
	return "", "", v
}

func verifyStreamAuth(req *http.Request, authSvc *auth.Service) (string, bool, error) {
	if authSvc == nil {
		return "", false, nil
	}
	// 第一优先：一次性短时流票据（nxt_ 前缀），单次消费即销毁并保留所属会话哈希供心跳周期复核；
	// 严格区分数据库存储故障（返回 503）与无效/过期票据（返回 401）。
	if ticket := strings.TrimSpace(req.URL.Query().Get("ticket")); ticket != "" {
		sessionHash, ok, err := authSvc.ConsumeStreamTicketSessionWithError(req.Context(), ticket, "racer_sse")
		if err != nil {
			return "", false, err
		}
		if !ok || strings.TrimSpace(sessionHash) == "" {
			return "", false, nil
		}
		return sessionHash, true, nil
	}
	// 第二优先：标准 Authorization: Bearer 令牌（严禁通过 ?token= 查询参数透传长效令牌防明文落入访问日志）。
	if bearer := strings.TrimSpace(auth.ExtractBearerToken(req.Header.Get("Authorization"))); bearer != "" {
		ok, err := authSvc.VerifySession(req.Context(), bearer)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, nil
		}
		return core.HashToken(bearer), true, nil
	}
	return "", false, nil
}

func writeSSEEventFrame(w http.ResponseWriter, eventName string, eventID int64, data []byte) error {
	if eventID > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\n", eventID); err != nil {
			return err
		}
	}
	if eventName != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "data: %s\n\n", data)
	return err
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
