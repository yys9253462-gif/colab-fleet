// 包 mcp 的 chi POST /mcp 端点挂载与控制面一键接入配置 Huma 路由实现。
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
)

const maxMCPBodyBytes = 1 * 1024 * 1024 // 1 MB 单次 JSON-RPC 请求体保护上限

func extractAPIKey(r *http.Request) string {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		if tok := strings.TrimSpace(authHeader[7:]); tok != "" {
			return tok
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// MountMCP 将标准 Streamable HTTP JSON-RPC 2.0 MCP 服务挂载到 POST /mcp，
// GET /mcp 默认隐藏工具清单，且对 Accept: text/event-stream 的 SSE 探测按规范返回 405 Method Not Allowed。
// 当构造 Service 时注入了 KeyVerifier，POST /mcp 将严格核验网关密钥与 mcp 作用域。
func MountMCP(r chi.Router, svc *Service) {
	if r == nil {
		return
	}
	r.Get("/mcp", func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(strings.ToLower(req.Header.Get("Accept")), "text/event-stream") {
			w.Header().Set("Allow", http.MethodPost)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      false,
				"message": "当前 MCP 端点仅支持无状态 POST /mcp JSON-RPC 2.0 调用，不提供 GET 事件流通道",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":               true,
			"service":          "星穹算力台（colab-nexus-v2）原生模型上下文协议服务端（MCP）",
			"protocol":         "Streamable HTTP JSON-RPC 2.0",
			"protocol_version": ProtocolVersion,
			"method_required":  "POST /mcp",
			"auth_header":      "Authorization: Bearer <sk-nexus-... 需包含 mcp（完整）或 mcp_read（只读）作用域>",
			"message":          "当前地址仅用于智能体协议对接，请使用 POST /mcp 提交标准 JSON-RPC 2.0 请求（如 initialize、tools/list、tools/call）。",
		})
	})

	r.Post("/mcp", func(w http.ResponseWriter, req *http.Request) {
		if svc == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(rpcErr(nil, -32000, "MCP 服务尚未初始化，请稍后重试"))
			return
		}
		started := time.Now()
		clientSource := extractMCPClientSource(req, svc.originSettings)
		var keyID string
		readOnly := false
		if svc.verifyScopedKey != nil || svc.verifyKey != nil {
			rawKey := extractAPIKey(req)
			// B08-10：鉴权查库前先按凭证哈希拦截高频 403 越权密钥，避免重复打库且绝不连坐共享 NAT 出口 IP。
			if ok403, retry403 := svc.checkForbiddenRawKey(rawKey); !ok403 {
				errMsg := "当前密钥权限不足的尝试过于频繁，请稍后重试"
				svc.recordMCPAuditWithSource(req.Context(), clientSource, "", "mcp.auth", http.StatusTooManyRequests, time.Since(started).Milliseconds(), errMsg)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Retry-After", strconv.Itoa(retry403))
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      nil,
					"error": map[string]any{
						"code":    -32001,
						"message": errMsg,
					},
				})
				return
			}
			// VER-P2-06 + S62 P2-11：查库前按来源 IP 校验失败配额并申请在途槽位；满封禁表时对新来源合法格式 sk-nexus- 密钥开放有界保护槽防饿死。
			allowed, retrySec, releaseAuth := svc.acquireAnonAuthAttemptForKey(clientSource, rawKey)
			if !allowed {
				errMsg := "来源地址鉴权失败过于频繁，请稍后重试"
				svc.recordMCPAuditWithSource(req.Context(), clientSource, "", "mcp.auth", http.StatusTooManyRequests, time.Since(started).Milliseconds(), errMsg)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Retry-After", strconv.Itoa(retrySec))
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      nil,
					"error": map[string]any{
						"code":    -32001,
						"message": errMsg,
					},
				})
				return
			}
			var statusCode int
			var err error
			// 槽位仅覆盖鉴权查库阶段，查库结束立即释放或原子转为失败计数，不影响长耗时工具调用。
			func() {
				authFailed := false
				defer func() {
					releaseAuth(authFailed)
				}()
				if svc.verifyScopedKey != nil {
					keyID, readOnly, statusCode, err = svc.verifyScopedKey(req.Context(), rawKey)
				} else {
					keyID, statusCode, err = svc.verifyKey(req.Context(), rawKey, "mcp")
				}
				if err != nil {
					if statusCode <= 0 {
						statusCode = http.StatusUnauthorized
					}
					// 仅对未识别身份或密钥无效/过期的 401（及无法识别 keyID 的拒绝）计入来源 IP 匿名限流桶；
					// 已识别合法密钥因缺少 mcp 作用域返回 403 时不连坐封禁共享 NAT 出口 IP，改按 keyID 单独频控。
					if statusCode == http.StatusUnauthorized || strings.TrimSpace(keyID) == "" {
						authFailed = true
					}
				} else {
					svc.recordVerifiedGatewayKey(rawKey)
				}
			}()
			if err != nil {
				if statusCode <= 0 {
					statusCode = http.StatusUnauthorized
				}
				if statusCode == http.StatusForbidden && strings.TrimSpace(keyID) != "" {
					svc.recordForbiddenRawKey(rawKey)
				}
				safeErrMsg := sanitizePublicAuthError(statusCode, err.Error())
				svc.recordMCPAuditWithSource(req.Context(), clientSource, keyID, "mcp.auth", statusCode, time.Since(started).Milliseconds(), safeErrMsg)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				if statusCode == http.StatusTooManyRequests {
					retrySec := 60
					var rlErr *RateLimitError
					if errors.As(err, &rlErr) && rlErr.RetryAfterSeconds > 0 {
						retrySec = rlErr.RetryAfterSeconds
					}
					w.Header().Set("Retry-After", strconv.Itoa(retrySec))
				}
				w.WriteHeader(statusCode)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      nil,
					"error": map[string]any{
						"code":    -32001,
						"message": safeErrMsg,
					},
				})
				return
			}
		}

		req.Body = http.MaxBytesReader(w, req.Body, maxMCPBodyBytes)
		body, err := io.ReadAll(req.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				errMsg := "请求体超过 1 MB 安全上限，请精简 JSON-RPC 参数后重试"
				svc.recordMCPAuditWithSource(req.Context(), clientSource, keyID, "mcp.parse", http.StatusRequestEntityTooLarge, time.Since(started).Milliseconds(), errMsg)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write(rpcErr(nil, -32600, errMsg))
				return
			}
			errMsg := "读取 JSON-RPC 报文失败"
			svc.recordMCPAuditWithSource(req.Context(), clientSource, keyID, "mcp.parse", http.StatusBadRequest, time.Since(started).Milliseconds(), errMsg)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(rpcErr(nil, -32700, errMsg))
			return
		}

		reqCtx := WithReadOnlyScope(req.Context(), readOnly)
		forwardedProto := extractRightmostForwardedProto(req.Header.Values("X-Forwarded-Proto"))
		origin := recipes.RequestOrigin(svc.originSettings, req.Host, req.RemoteAddr, forwardedProto, req.TLS != nil)
		reqCtx = context.WithValue(reqCtx, originKey{}, origin)
		respBody, isNotification, meta := svc.handleJSONRPCWithMeta(reqCtx, body)
		if isNotification {
			svc.recordMCPAuditWithSource(req.Context(), clientSource, keyID, meta.methodTag, http.StatusAccepted, time.Since(started).Milliseconds(), "")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		svc.recordMCPAuditWithSource(req.Context(), clientSource, keyID, meta.methodTag, meta.auditCode, time.Since(started).Milliseconds(), meta.auditErr)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if meta.auditCode == http.StatusForbidden {
			w.WriteHeader(http.StatusForbidden)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(respBody)
	})
}

// sanitizePublicAuthError 防止底层数据库/SQL 报错原文及敏感凭据经公网鉴权失败响应外泄。
func sanitizePublicAuthError(statusCode int, raw string) string {
	clean := truncateValidUTF8(redactSensitiveErrorText(raw), maxMCPAuditErrRunes)
	if statusCode >= http.StatusInternalServerError {
		return "网关鉴权存储暂不可用，请稍后重试"
	}
	if clean != "" && isDatabaseOrDriverError(errors.New(clean), clean) {
		return "网关鉴权存储暂不可用，请稍后重试"
	}
	if clean == "" {
		return "网关接口密钥无效或已禁用"
	}
	return clean
}

// parseMCPForwardedIP 解析代理转发头中的单段地址，兼容裸 IPv4/IPv6、IPv4:port 与 [IPv6]:port。
func parseMCPForwardedIP(raw string) (string, bool) {
	cand := strings.TrimSpace(raw)
	if cand == "" {
		return "", false
	}
	if host, _, err := net.SplitHostPort(cand); err == nil {
		cand = host
	}
	cand = strings.Trim(strings.TrimSpace(cand), "[]")
	parsed := net.ParseIP(cand)
	if parsed == nil {
		return "", false
	}
	return parsed.String(), true
}

// extractRightmostUntrustedIP 从多行或逗号分隔的转发头中自右向左跳过空段与可信代理，提取最靠近客户端的合法 IP；
// 若遇到无法解析的非法段则标 sawInvalid=true 立即中止；hasNonEmpty 指示该头是否存在任意非空白段，
// 防止全为可信代理的 X-Forwarded-For 跌落采信客户端伪造且未清洗的 X-Real-IP。
func extractRightmostUntrustedIP(values []string, settings core.Settings) (ip string, sawInvalid bool, hasNonEmpty bool) {
	for i := len(values) - 1; i >= 0; i-- {
		parts := strings.Split(values[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			seg := strings.TrimSpace(parts[j])
			if seg == "" {
				continue
			}
			hasNonEmpty = true
			norm, ok := parseMCPForwardedIP(seg)
			if !ok {
				return "", true, true
			}
			if settings.IsTrustedProxyAddr(norm) {
				continue
			}
			return norm, false, true
		}
	}
	return "", false, hasNonEmpty
}

// extractRightmostForwardedProto 从多行或逗号分隔的 X-Forwarded-Proto 头自右向左提取最右非空协议段，
// 与全站 http_middleware.go 口径一致，防客户端伪造前置明文协议覆盖后端可信反代。
func extractRightmostForwardedProto(values []string) string {
	for i := len(values) - 1; i >= 0; i-- {
		parts := strings.Split(values[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			if p := strings.TrimSpace(parts[j]); p != "" {
				return p
			}
		}
	}
	return ""
}

func extractMCPClientSource(r *http.Request, settings core.Settings) string {
	if r == nil {
		return "unknown"
	}
	peer := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.Trim(peer, "[]")
	if !settings.TrustProxyHeaders || !settings.IsTrustedProxyAddr(peer) {
		if peer == "" {
			return "unknown"
		}
		return peer
	}
	if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
		ip, sawInvalid, hasNonEmpty := extractRightmostUntrustedIP(lines, settings)
		if ip != "" {
			return ip
		}
		if sawInvalid || hasNonEmpty {
			if peer == "" {
				return "unknown"
			}
			return peer
		}
	}
	if xriLines := r.Header.Values("X-Real-IP"); len(xriLines) > 0 {
		if ip, sawInvalid, _ := extractRightmostUntrustedIP(xriLines, settings); ip != "" && !sawInvalid {
			return ip
		}
	}
	if peer == "" {
		return "unknown"
	}
	return peer
}

func extractRPCMethodTag(rawBody []byte) string {
	var probe struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(rawBody, &probe) != nil || strings.TrimSpace(probe.Method) == "" {
		return "mcp.invalid"
	}
	m := strings.TrimSpace(probe.Method)
	if m == "tools/call" && len(probe.Params) > 0 {
		var tp struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(probe.Params, &tp) == nil && strings.TrimSpace(tp.Name) != "" {
			return sanitizeAuditMethod("tools/call:" + strings.TrimSpace(tp.Name))
		}
	}
	return sanitizeAuditMethod(m)
}

func inspectRPCResponseStatus(respBody []byte) (int, string) {
	var parsed struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(respBody, &parsed) != nil {
		return http.StatusOK, ""
	}
	if parsed.Error != nil {
		if parsed.Error.Code == ErrCodeForbidden {
			return http.StatusForbidden, parsed.Error.Message
		}
		return http.StatusBadRequest, parsed.Error.Message
	}
	if parsed.Result != nil && parsed.Result.IsError {
		msg := "MCP 工具执行返回业务错误"
		if len(parsed.Result.Content) > 0 && strings.TrimSpace(parsed.Result.Content[0].Text) != "" {
			msg = parsed.Result.Content[0].Text
		}
		return http.StatusBadRequest, msg
	}
	return http.StatusOK, ""
}

type snippetReq struct {
	Authorization   string `header:"Authorization" doc:"管理员会话令牌"`
	Host            string `header:"Host" doc:"请求主机头（反代自动推导公网接入地址）"`
	ForwardedHost   string `header:"X-Forwarded-Host" doc:"反向代理透传的公网主机头"`
	ForwardedProto  string `header:"X-Forwarded-Proto" doc:"反向代理透传的协议头（http/https）"`
	forwardedProtos []string
	directHost      string
	directProto     string
	peer            string
}

func (in *snippetReq) Resolve(ctx huma.Context) []error {
	// net/http 将网络请求的 Host 保存到 Request.Host，普通头映射中没有这个值。
	in.directHost = ctx.Host()
	in.peer = ctx.RemoteAddr()
	if ctx.TLS() != nil {
		in.directProto = "https"
	}
	ctx.EachHeader(func(name, value string) {
		if strings.EqualFold(name, "X-Forwarded-Proto") {
			in.forwardedProtos = append(in.forwardedProtos, value)
		}
	})
	return nil
}

// RegisterRoutes 注册 MCP 一键接入配置片段控制面接口（统一走管理员会话鉴权）。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service, publicBaseURL string) {
	type snippetOut struct {
		Body struct {
			ProtocolVersion string           `json:"protocol_version" doc:"MCP 协议版本号"`
			Endpoint        string           `json:"endpoint" doc:"MCP 接入地址"`
			Tools           []ToolDefinition `json:"tools" doc:"可用工具声明列表"`
			ClientConfig    map[string]any   `json:"client_config" doc:"可直接复制至编程智能体的配置片段"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-mcp-snippet",
		Method:      http.MethodGet,
		Path:        "/api/mcp/snippet",
		Summary:     "获取一键复制的智能体 MCP 接入配置与工具清单",
		Tags:        []string{"智能体协议（MCP）"},
	}, func(ctx context.Context, input *snippetReq) (*snippetOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		settings := core.Settings{}
		if svc != nil {
			settings = svc.originSettings
		}
		if publicBaseURL != "" {
			settings.PublicBaseURL = publicBaseURL
		}
		proto := extractRightmostForwardedProto(inValuesOrFallback(input.forwardedProtos, input.ForwardedProto))
		base := recipes.RequestOrigin(settings, input.directHost, input.peer, proto, input.directProto == "https")
		if base == "" {
			base = "http://127.0.0.1:8765"
		}
		endpoint := base + "/mcp"
		out := &snippetOut{}
		out.Body.ProtocolVersion = ProtocolVersion
		out.Body.Endpoint = endpoint
		out.Body.Tools = ToolsSchema()
		out.Body.ClientConfig = map[string]any{
			"mcpServers": map[string]any{
				"colab-nexus": map[string]any{
					"type": "http",
					"url":  endpoint,
					"headers": map[string]string{
						"Authorization": "Bearer <替换为您的 sk-nexus-... 网关密钥>",
					},
				},
			},
		}
		return out, nil
	})
}

func inValuesOrFallback(values []string, fallback string) []string {
	if len(values) > 0 {
		return values
	}
	if strings.TrimSpace(fallback) != "" {
		return []string{fallback}
	}
	return nil
}
