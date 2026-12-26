package colab

import (
	"container/list"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// cliNativeTransportEnv 允许通过环境变量一键关闭原生 Go 传输引擎，立即回退官方 Python 子进程。
	// 默认（空串 / auto / on）在检测到明文钥匙串凭据时自动启用；设为 off / 0 / false 强制禁用。
	cliNativeTransportEnv = "COLAB_NEXUS_CLI_NATIVE_TRANSPORT"

	cliKeyringService = "google-colab-cli"
	cliKeyringUser    = "oauth_token"

	// 提前 2 分钟刷新访问令牌，避免请求在途过期。
	cliNativeRefreshLeeway = 2 * time.Minute
)

// 包内端点常量与测试覆盖钩子（生产恒为官方默认地址与严格安全拨号）。
var (
	nativeColabBaseURL             = DefaultColabBaseURL
	nativeTokenInfoURL             = "https://oauth2.googleapis.com/tokeninfo"
	nativeTokenURLOverride         = ""
	nativeDisablePinnedDialForTest = false
	cliNativeRefreshTimeout        = 20 * time.Second
)

func cliNativeTransportDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(cliNativeTransportEnv))) {
	case "off", "0", "false", "no", "disabled":
		return true
	default:
		return false
	}
}

// escapeKeyringINI 严格复刻 keyrings.alt/escape.py 的 INI 转义规则：
// 仅保留 ASCII 字母与数字，其余 UTF-8 字节编码为 _%02X（大写十六进制）。
func escapeKeyringINI(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02X", c)
		}
	}
	return b.String()
}

type cliOAuthCreds struct {
	Token        string
	RefreshToken string
	TokenURI     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	Expiry       time.Time
	rawFields    map[string]json.RawMessage
}

func parseCLIOAuthCredsJSON(raw []byte) (*cliOAuthCreds, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("官方命令行凭据 JSON 结构无效")
	}
	var parsed struct {
		Token        string   `json:"token"`
		RefreshToken string   `json:"refresh_token"`
		TokenURI     string   `json:"token_uri"`
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		Scopes       []string `json:"scopes"`
		Expiry       string   `json:"expiry"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("官方命令行凭据字段解析失败")
	}
	creds := &cliOAuthCreds{
		Token:        strings.TrimSpace(parsed.Token),
		RefreshToken: strings.TrimSpace(parsed.RefreshToken),
		TokenURI:     strings.TrimSpace(parsed.TokenURI),
		ClientID:     strings.TrimSpace(parsed.ClientID),
		ClientSecret: strings.TrimSpace(parsed.ClientSecret),
		Scopes:       parsed.Scopes,
		rawFields:    fields,
	}
	if creds.Token == "" && creds.RefreshToken == "" {
		return nil, errors.New("官方命令行凭据缺少访问令牌与刷新令牌")
	}
	if exp := strings.TrimSpace(parsed.Expiry); exp != "" {
		creds.Expiry = parseCLICredsExpiry(exp)
	}
	return creds, nil
}

func parseCLICredsExpiry(raw string) time.Time {
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func (c *cliOAuthCreds) clone() *cliOAuthCreds {
	if c == nil {
		return nil
	}
	cp := *c
	if len(c.Scopes) > 0 {
		cp.Scopes = append([]string(nil), c.Scopes...)
	}
	if c.rawFields != nil {
		cp.rawFields = make(map[string]json.RawMessage, len(c.rawFields))
		for k, v := range c.rawFields {
			cp.rawFields[k] = append(json.RawMessage(nil), v...)
		}
	}
	return &cp
}

func (c *cliOAuthCreds) marshalJSON() ([]byte, error) {
	fields := make(map[string]json.RawMessage, len(c.rawFields)+4)
	for k, v := range c.rawFields {
		fields[k] = v
	}
	setField := func(k string, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		fields[k] = b
		return nil
	}
	if err := setField("token", c.Token); err != nil {
		return nil, err
	}
	if c.RefreshToken != "" {
		if err := setField("refresh_token", c.RefreshToken); err != nil {
			return nil, err
		}
	}
	if c.TokenURI != "" {
		if err := setField("token_uri", c.TokenURI); err != nil {
			return nil, err
		}
	}
	if c.ClientID != "" {
		if err := setField("client_id", c.ClientID); err != nil {
			return nil, err
		}
	}
	if c.ClientSecret != "" {
		if err := setField("client_secret", c.ClientSecret); err != nil {
			return nil, err
		}
	}
	if len(c.Scopes) > 0 {
		if err := setField("scopes", c.Scopes); err != nil {
			return nil, err
		}
	}
	if !c.Expiry.IsZero() {
		if err := setField("expiry", c.Expiry.UTC().Format("2006-01-02T15:04:05.000000Z")); err != nil {
			return nil, err
		}
	}
	return json.Marshal(fields)
}

// keyringINIEntry 定位 PlaintextKeyring INI 文件中的目标节与键值行范围，便于原子更新时保留其余节与键。
type keyringINIEntry struct {
	lines        []string
	secStart     int // [section] 行下标；-1 表示未找到
	secEnd       int // 该节末尾后的下一行下标
	optStart     int // key = ... 起始行下标；-1 表示未找到
	optEnd       int // 该选项及所有缩进续行后的下一行下标
	optKey       string
	decodedValue []byte
}

func parseKeyringINI(raw []byte) (keyringINIEntry, error) {
	wantSec := escapeKeyringINI(cliKeyringService)
	wantKey := escapeKeyringINI(cliKeyringUser)

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	// 去掉末尾空换行拆分出的尾部空元素以便重建时格式整洁。
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	res := keyringINIEntry{lines: lines, secStart: -1, secEnd: len(lines), optStart: -1, optEnd: -1}
	inTargetSec := false
	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			secName := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if inTargetSec {
				res.secEnd = i
				break
			}
			if strings.EqualFold(secName, wantSec) || strings.EqualFold(secName, cliKeyringService) {
				inTargetSec = true
				res.secStart = i
			}
			i++
			continue
		}
		if !inTargetSec || trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			i++
			continue
		}
		// 只有非空白开头的行才是选项首行。
		if line[0] == ' ' || line[0] == '\t' {
			i++
			continue
		}
		sep := strings.IndexAny(line, "=:")
		if sep < 0 {
			i++
			continue
		}
		key := strings.TrimSpace(line[:sep])
		firstVal := strings.TrimSpace(line[sep+1:])
		end := i + 1
		var valParts []string
		if firstVal != "" {
			valParts = append(valParts, firstVal)
		}
		for end < len(lines) {
			next := lines[end]
			if next == "" {
				// 空行在 configparser 中仅当其后仍紧跟缩进行时属于续行；此处不吞空行。
				break
			}
			if next[0] == ' ' || next[0] == '\t' {
				if part := strings.TrimSpace(next); part != "" {
					valParts = append(valParts, part)
				}
				end++
				continue
			}
			break
		}
		if strings.EqualFold(key, wantKey) || strings.EqualFold(key, cliKeyringUser) {
			b64 := strings.Join(valParts, "")
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return res, fmt.Errorf("解码官方命令行钥匙串凭据失败: %w", err)
			}
			res.optStart = i
			res.optEnd = end
			res.optKey = key
			res.decodedValue = decoded
		}
		i = end
	}
	if res.optStart < 0 {
		return res, errors.New("官方命令行钥匙串中未找到授权凭据项")
	}
	return res, nil
}

// formatKeyringINIOption 生成 100% 兼容 Python RawConfigParser + keyrings.alt.file.PlaintextKeyring 的多行 base64 INI 块。
func formatKeyringINIOption(key string, jsonBytes []byte) []string {
	if key == "" {
		key = strings.ToLower(escapeKeyringINI(cliKeyringUser))
	}
	encoded := base64.StdEncoding.EncodeToString(jsonBytes)
	out := make([]string, 0, len(encoded)/76+2)
	out = append(out, key+" = ")
	for i := 0; i < len(encoded); i += 76 {
		end := min(i+76, len(encoded))
		out = append(out, "\t"+encoded[i:end])
	}
	return out
}

func updateKeyringINIBytes(existing []byte, jsonBytes []byte) ([]byte, error) {
	entry, err := parseKeyringINI(existing)
	if err != nil {
		// 若文件损坏或不存在目标项，重建标准单节结构。
		sec := escapeKeyringINI(cliKeyringService)
		var out []string
		out = append(out, "["+sec+"]")
		out = append(out, formatKeyringINIOption("", jsonBytes)...)
		out = append(out, "")
		return []byte(strings.Join(out, "\n") + "\n"), nil
	}
	optLines := formatKeyringINIOption(entry.optKey, jsonBytes)
	out := make([]string, 0, len(entry.lines)-(entry.optEnd-entry.optStart)+len(optLines))
	out = append(out, entry.lines[:entry.optStart]...)
	out = append(out, optLines...)
	out = append(out, entry.lines[entry.optEnd:]...)
	return []byte(strings.Join(out, "\n") + "\n"), nil
}

type cliCredFileCandidate struct {
	path         string
	isLegacyJSON bool
}

func candidateCLICredFiles(home string) []cliCredFileCandidate {
	linuxCfg := filepath.Join(home, ".local", "share", "python_keyring", "keyring_pass.cfg")
	winCfg := filepath.Join(home, ".local", "share", "Python Keyring", "keyring_pass.cfg")
	legacy := filepath.Join(home, ".config", "colab-cli", "token.json")
	if runtime.GOOS == "windows" {
		return []cliCredFileCandidate{
			{path: winCfg},
			{path: linuxCfg},
			{path: legacy, isLegacyJSON: true},
		}
	}
	return []cliCredFileCandidate{
		{path: linuxCfg},
		{path: winCfg},
		{path: legacy, isLegacyJSON: true},
	}
}

type cliNativeAuthState struct {
	cacheMu      sync.Mutex
	refreshSem   chan struct{}
	path         string
	isLegacyJSON bool
	modTime      time.Time
	size         int64
	creds        *cliOAuthCreds
}

var cliNativeAuthCache sync.Map // cleanHome -> *cliNativeAuthState

func nativeAuthStateForHome(home string) *cliNativeAuthState {
	clean := filepath.Clean(home)
	if v, ok := cliNativeAuthCache.Load(clean); ok {
		return v.(*cliNativeAuthState)
	}
	st := &cliNativeAuthState{refreshSem: make(chan struct{}, 1)}
	actual, _ := cliNativeAuthCache.LoadOrStore(clean, st)
	return actual.(*cliNativeAuthState)
}

func readAndParseCLICredCandidate(cand cliCredFileCandidate) (*cliOAuthCreds, os.FileInfo, bool) {
	info, err := os.Stat(cand.path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, false
	}
	// 文件存在但暂时为 0 字节或半写入时（Python keyrings.alt 非原子截断覆写窗口），返回 existButTransient=true 供上层短重试。
	if info.Size() <= 0 || info.Size() > 256<<10 {
		return nil, nil, info.Size() == 0
	}
	raw, err := os.ReadFile(cand.path)
	if err != nil {
		return nil, nil, true
	}
	var jsonBytes []byte
	if cand.isLegacyJSON {
		jsonBytes = raw
	} else {
		entry, err := parseKeyringINI(raw)
		if err != nil {
			return nil, nil, true
		}
		jsonBytes = entry.decodedValue
	}
	creds, err := parseCLIOAuthCredsJSON(jsonBytes)
	if err != nil {
		return nil, nil, true
	}
	// 严格校验 token_uri 防止 SSRF，非官方域名拒走原生路径（回退并由上层拦截）。
	if creds.TokenURI != "" && nativeTokenURLOverride == "" {
		if _, err := ValidateGoogleTokenURI(creds.TokenURI); err != nil {
			return nil, nil, false
		}
	}
	return creds, info, false
}

func (s *cliNativeAuthState) loadLocked(home string) (*cliOAuthCreds, string, bool, error) {
	cands := candidateCLICredFiles(home)
	// 若已缓存文件且磁盘 mtime/size 未变，且不存在已出现的更高优先级候选文件，则直接复用。
	if s.path != "" && s.creds != nil {
		higherAppeared := false
		for _, cand := range cands {
			if cand.path == s.path {
				break
			}
			if hi, err := os.Stat(cand.path); err == nil && hi.Mode().IsRegular() {
				higherAppeared = true
				break
			}
		}
		if !higherAppeared {
			if info, err := os.Stat(s.path); err == nil && info.Mode().IsRegular() &&
				info.ModTime().UTC().Equal(s.modTime) && info.Size() == s.size {
				return s.creds.clone(), s.path, s.isLegacyJSON, nil
			}
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(15 * time.Millisecond)
		}
		sawTransient := false
		for _, cand := range cands {
			creds, info, transient := readAndParseCLICredCandidate(cand)
			if creds != nil && info != nil {
				s.path = cand.path
				s.isLegacyJSON = cand.isLegacyJSON
				s.modTime = info.ModTime().UTC()
				s.size = info.Size()
				s.creds = creds
				return creds.clone(), s.path, s.isLegacyJSON, nil
			}
			if transient {
				sawTransient = true
			}
		}
		if !sawTransient {
			break
		}
	}
	s.path = ""
	s.creds = nil
	return nil, "", false, errors.New("未检测到可用的官方命令行明文凭据")
}

// PurgeCLIProfileRuntimeState 释放指定官方命令行账号目录对应的全部进程级运行态缓存、限流桶与目录锁，
// 供账号删除及过期环境目录清理时回收内存，防止长期运行后全局映射只增不减。
func PurgeCLIProfileRuntimeState(cliHome string) {
	clean := strings.TrimSpace(cliHome)
	if clean == "" {
		return
	}
	clean = filepath.Clean(clean)
	if v, ok := cliNativeAuthCache.LoadAndDelete(clean); ok {
		if st, ok := v.(*cliNativeAuthState); ok && st != nil {
			st.cacheMu.Lock()
			st.path = ""
			st.modTime = time.Time{}
			st.size = 0
			st.creds = nil
			st.cacheMu.Unlock()
		}
	}
	defaultCLIAsyncQuotaLimiter.deleteHome(clean)
	cliSessionsFileLocks.Delete(clean)
	cliSidecarFileLocks.Delete(clean)
}

// nativeTransportEnabled 判断当前官方命令行账号环境是否启用原生 Go HTTP/2 直连引擎。
// 在开关未关闭、非网页 ADC 模式、且磁盘存在合法明文钥匙串凭据时自动启用；
// 假命令行测试环境或系统级加密钥匙串自动无缝回退官方 Python 子进程。
func (p *CLIProfile) nativeTransportEnabled() bool {
	if p == nil || p.UsesWebADC() || cliNativeTransportDisabled() {
		return false
	}
	state := nativeAuthStateForHome(p.home)
	state.cacheMu.Lock()
	defer state.cacheMu.Unlock()
	_, _, _, err := state.loadLocked(p.home)
	return err == nil
}

const defaultMaxSharedNativeTransports = 64

// sharedNativeTransportMaxEntries 控制共享原生 HTTP/2 传输层有界 LRU 缓存容量上限（默认 64）。
var sharedNativeTransportMaxEntries = defaultMaxSharedNativeTransports

type nativeTransportLRUEntry struct {
	key string
	tr  *http.Transport
}

type nativeTransportLRU struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

func newNativeTransportLRU() *nativeTransportLRU {
	return &nativeTransportLRU{
		order:   list.New(),
		entries: make(map[string]*list.Element),
	}
}

func (c *nativeTransportLRU) get(key string) (*http.Transport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false
	}
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*nativeTransportLRUEntry).tr, true
}

func (c *nativeTransportLRU) putOrGet(key string, tr *http.Transport) *http.Transport {
	var toClose []*http.Transport
	c.mu.Lock()
	if c.order == nil {
		c.order = list.New()
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if elem, exists := c.entries[key]; exists {
		c.order.MoveToFront(elem)
		actual := elem.Value.(*nativeTransportLRUEntry).tr
		c.mu.Unlock()
		if tr != nil && tr != actual {
			tr.CloseIdleConnections()
		}
		return actual
	}
	elem := c.order.PushFront(&nativeTransportLRUEntry{key: key, tr: tr})
	c.entries[key] = elem
	limit := sharedNativeTransportMaxEntries
	if limit <= 0 {
		limit = defaultMaxSharedNativeTransports
	}
	for c.order.Len() > limit {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		ent := oldest.Value.(*nativeTransportLRUEntry)
		c.order.Remove(oldest)
		delete(c.entries, ent.key)
		if ent.tr != nil {
			toClose = append(toClose, ent.tr)
		}
	}
	c.mu.Unlock()
	for _, oldTr := range toClose {
		oldTr.CloseIdleConnections()
	}
	return tr
}

func (c *nativeTransportLRU) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *nativeTransportLRU) clear() {
	var toClose []*http.Transport
	c.mu.Lock()
	for k, elem := range c.entries {
		if ent, ok := elem.Value.(*nativeTransportLRUEntry); ok && ent.tr != nil {
			toClose = append(toClose, ent.tr)
		}
		delete(c.entries, k)
	}
	if c.order != nil {
		c.order.Init()
	}
	c.mu.Unlock()
	for _, tr := range toClose {
		tr.CloseIdleConnections()
	}
}

// sharedNativeTransports 有界 LRU 缓存本机直连及各默认代理的长连接 HTTP/2 Transport，
// 避免重复 TCP/TLS 握手，并在超出容量淘汰时主动关闭旧传输层空闲连接。
var sharedNativeTransports = newNativeTransportLRU()

func (p *CLIProfile) resolveDefaultProxyForNative() (string, error) {
	if p.directOnly {
		return "", nil
	}
	dp, cfgErr := p.defaultProxyConfig()
	if cfgErr != nil {
		return "", cfgErr
	}
	if dp != "" {
		return dp, nil
	}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			clean, err := ValidateCLIProxy(raw)
			if err != nil {
				return "", err
			}
			return clean, nil
		}
	}
	return "", nil
}

// buildNativeHTTPClient 为原生 Go 官方命令行引擎构造 HTTP/2 客户端：
// 1）dial != nil（多区域代理路由）：直接经该 dial 建连，绕过本地回环代理桥，用完调用返回的 cleanup 清理空闲连接；
// 2）dial == nil（直连或默认出口代理）：复用共享 HTTP/2 连接池（KeepAlive 15s），消除反复 TLS 握手开销。
func (p *CLIProfile) buildNativeHTTPClient(dial DialContextFunc, timeout time.Duration) (*http.Client, func(), error) {
	if timeout <= 0 {
		timeout = time.Duration(cliRequestTimeoutSeconds()) * time.Second
	}
	if dial != nil {
		hc, err := BuildHTTPClient(dial, "", timeout)
		if err != nil {
			return nil, nil, err
		}
		tr, _ := hc.Transport.(*http.Transport)
		cleanup := func() {
			if tr != nil {
				tr.CloseIdleConnections()
			}
		}
		return hc, cleanup, nil
	}

	proxyURL, err := p.resolveDefaultProxyForNative()
	if err != nil {
		return nil, nil, err
	}
	cacheKey := fmt.Sprintf("direct=%t|proxy=%s|test=%t", p.directOnly, tunnelProxyDigest(proxyURL), nativeDisablePinnedDialForTest)
	tr, ok := sharedNativeTransports.get(cacheKey)
	if !ok {
		var hc *http.Client
		if nativeDisablePinnedDialForTest && proxyURL == "" {
			nd := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}
			tr = &http.Transport{
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          64,
				MaxIdleConnsPerHost:   16,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ExpectContinueTimeout: 2 * time.Second,
				DialContext:           nd.DialContext,
			}
		} else {
			hc, err = BuildHTTPClient(nil, proxyURL, timeout)
			if err != nil {
				return nil, nil, err
			}
			tr = hc.Transport.(*http.Transport)
			tr.MaxIdleConns = 64
			tr.MaxIdleConnsPerHost = 16
			tr.IdleConnTimeout = 90 * time.Second
			if proxyURL == "" {
				nd := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}
				tr.DialContext = newPinnedSafeDialContext(nd)
			}
		}
		tr = sharedNativeTransports.putOrGet(cacheKey, tr)
	}
	hc := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return hc, func() {}, nil
}

// nativeAccessToken 返回可用的谷歌 OAuth 访问令牌；过期前 2 分钟或强制刷新时自动换新并原子写回明文钥匙串。
// 读缓存仅短暂持 cacheMu，网络刷新改用可按 ctx 取消的通道信号量串行化，避免慢代理刷新队头阻塞同账号其他并发协程。
func (p *CLIProfile) nativeAccessToken(ctx context.Context, dial DialContextFunc, forceRefresh bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	state := nativeAuthStateForHome(p.home)

	state.cacheMu.Lock()
	creds, credPath, isLegacyJSON, err := state.loadLocked(p.home)
	state.cacheMu.Unlock()
	if err != nil {
		return "", ErrAuth
	}
	seenToken := creds.Token
	if !forceRefresh && creds.Token != "" && (creds.Expiry.IsZero() || time.Until(creds.Expiry) > cliNativeRefreshLeeway) {
		return creds.Token, nil
	}
	if creds.RefreshToken == "" || creds.ClientID == "" {
		if !forceRefresh && creds.Token != "" {
			return creds.Token, nil
		}
		return "", ErrAuth
	}

	select {
	case state.refreshSem <- struct{}{}:
		defer func() { <-state.refreshSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// 取得刷新权后重检缓存：若前序等待期间同伴已完成刷新并写入有效新令牌，直接复用避免重复打谷歌令牌端点。
	state.cacheMu.Lock()
	creds, credPath, isLegacyJSON, err = state.loadLocked(p.home)
	state.cacheMu.Unlock()
	if err != nil {
		return "", ErrAuth
	}
	tokenFresh := creds.Token != "" && (creds.Expiry.IsZero() || time.Until(creds.Expiry) > cliNativeRefreshLeeway)
	if tokenFresh && (!forceRefresh || creds.Token != seenToken) {
		return creds.Token, nil
	}
	if creds.RefreshToken == "" || creds.ClientID == "" {
		if !forceRefresh && creds.Token != "" {
			return creds.Token, nil
		}
		return "", ErrAuth
	}

	refreshTimeout := cliNativeRefreshTimeout
	if refreshTimeout <= 0 {
		refreshTimeout = 20 * time.Second
	}
	hc, cleanup, err := p.buildNativeHTTPClient(dial, refreshTimeout)
	if err != nil {
		if dial != nil {
			return "", fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return "", err
	}
	defer cleanup()

	cfg := OAuthConfig{
		ClientID:     creds.ClientID,
		ClientSecret: creds.ClientSecret,
		TokenURL:     DefaultGoogleTokenURL,
		HTTPClient:   hc,
	}
	tokenURI := creds.TokenURI
	if nativeTokenURLOverride != "" {
		cfg.TokenURL = nativeTokenURLOverride
		tokenURI = ""
	}
	oauthClient, err := NewOAuthClient(cfg)
	if err != nil {
		return "", err
	}
	refreshed, err := oauthClient.RefreshToken(ctx, creds.RefreshToken, tokenURI, creds.ClientID, creds.ClientSecret)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() == nil && dial != nil {
				return "", fmt.Errorf("%w：经代理刷新访问令牌超时", ErrCLIProxyFailed)
			}
			return "", err
		}
		if errors.Is(err, ErrRateLimit) {
			return "", err
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return "", err
		}
		if errors.Is(err, ErrOAuthExchangeFailed) || errors.Is(err, ErrInvalidTokenURI) || errors.Is(err, ErrOAuthConfigIncomplete) {
			return "", ErrAuth
		}
		if dial != nil {
			return "", fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return "", err
	}

	prevRefreshToken := creds.RefreshToken
	rotatedRefreshToken := refreshed.RefreshToken != "" && refreshed.RefreshToken != prevRefreshToken
	creds.Token = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		creds.RefreshToken = refreshed.RefreshToken
	}
	if refreshed.Scope != "" {
		creds.Scopes = strings.Fields(refreshed.Scope)
	}
	creds.Expiry = refreshed.ExpiresAt.UTC()

	// 原子写回磁盘严格在 cacheMu 锁外执行（外层已由 refreshSem 串行化），避免最多 600ms 文件锁重试睡眠阻塞读路径；
	// 仅在写盘成功后更新内存缓存与文件元信息，防止写盘失败时静默覆写内存缓存造成凭据失步。
	info, writeErr := writeCLICredsAtomic(credPath, isLegacyJSON, creds)
	if writeErr != nil || info == nil {
		errDesc := "写回凭据文件返回空文件信息"
		if writeErr != nil {
			errDesc = RedactSecrets(writeErr.Error())
		}
		log.Printf("[星穹二代] 官方命令行刷新访问令牌后写回凭据文件失败（已脱敏，未覆写内存缓存）：%s", errDesc)
		if rotatedRefreshToken {
			return "", fmt.Errorf("官方命令行刷新令牌已轮换但写回凭据文件失败：%s", errDesc)
		}
		return creds.Token, nil
	}

	state.cacheMu.Lock()
	state.path = credPath
	state.isLegacyJSON = isLegacyJSON
	state.modTime = info.ModTime().UTC()
	state.size = info.Size()
	state.creds = creds.clone()
	state.cacheMu.Unlock()
	return creds.Token, nil
}

func writeCLICredsAtomic(credPath string, isLegacyJSON bool, creds *cliOAuthCreds) (os.FileInfo, error) {
	jsonBytes, err := creds.marshalJSON()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(credPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := credPath + ".lock"
	lf, err := openCLILockFile(lockPath)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	acquired := false
	for range 40 {
		ok, lErr := tryCLIFileLock(lf)
		if lErr != nil {
			return nil, lErr
		}
		if ok {
			acquired = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !acquired {
		return nil, errors.New("无法获取官方命令行凭据写入锁")
	}

	var payload []byte
	if isLegacyJSON {
		payload = append(jsonBytes, '\n')
	} else {
		existing, readErr := os.ReadFile(credPath)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("读取官方命令行钥匙串原文件失败: %w", readErr)
		}
		payload, err = updateKeyringINIBytes(existing, jsonBytes)
		if err != nil {
			return nil, err
		}
	}

	if err := atomicWritePrivateFile(credPath, payload); err != nil {
		return nil, err
	}
	return os.Stat(credPath)
}

func atomicWritePrivateFile(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".nexus-atomic-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := renameCLIFileAtomic(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
