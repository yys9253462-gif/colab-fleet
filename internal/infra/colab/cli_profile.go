package colab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CLIProfile runs the unmodified upstream CLI with the operator-selected binary and private home.
type CLIProfile struct {
	bin, home, webADC string
	directOnly        bool
	// 首次身份核验固定本对象的账号。缓存复用期间若登录身份变化，禁止按空清单重试。
	initialIdentity atomic.Pointer[string]
	// proxyMu 保护 defaultProxy：同一 profile 会被 60 秒缓存共享给并发的多区域探测、扫描与释放调用。
	proxyMu         sync.RWMutex
	defaultProxy    string
	defaultProxyErr error
	// quotaMu 保护异步公开接口配额项目编号及失效回调，确保同号多区域并发探测无数据竞态。
	quotaMu      sync.RWMutex
	quotaProject string
	onQuotaStale func(projectID, reason string)
	quotaParent  *CLIProfile
	// pendingDelMu 记录已通过 DeletePublicRuntimeWithEndpoint 发起删除但尚未经 404 核验离线的 runtimeID -> 隧道端点，
	// 待 ConfirmPublicRuntimeAbsent 确认结构化 404 后一并清理本地 sessions.json，绝不在未确认停机前提前销毁会话映射。
	pendingDelMu        sync.Mutex
	pendingDelEndpoints map[string]string
}

// SetQuotaProject 线程安全地设置官方命令行账号调用谷歌公开异步接口使用的配额项目编号。
// 传入空串时清空配置；传入非法格式时自动拒绝并清空，杜绝请求头注入风险。
func (p *CLIProfile) SetQuotaProject(projectID string) {
	if p == nil {
		return
	}
	clean := ""
	if projectID != "" {
		validated, err := ValidateQuotaProjectID(projectID)
		if err == nil {
			clean = validated
		}
	}
	p.quotaMu.Lock()
	p.quotaProject = clean
	p.quotaMu.Unlock()
}

// QuotaProject 线程安全地读取当前已配置的谷歌云配额项目编号。
func (p *CLIProfile) QuotaProject() string {
	if p == nil {
		return ""
	}
	p.quotaMu.RLock()
	defer p.quotaMu.RUnlock()
	return p.quotaProject
}

// CanAttemptAsyncNow 只读探测当前账号此刻是否可直接尝试谷歌公开异步分配通道
// （未通过环境变量禁用、已配置有效配额项目，且同账号当前无异步请求在途、未处于 62 秒冷却或 65 秒 429 退避窗内）。
func (p *CLIProfile) CanAttemptAsyncNow() bool {
	if p == nil || p.UsesWebADC() || CLIAsyncAllocDisabled() || p.QuotaProject() == "" {
		return false
	}
	return defaultCLIAsyncQuotaLimiter.canAttempt(p.home, cliAsyncQuotaNow())
}

// AsyncQuotaRemaining 只读返回当前账号异步公开通道距离下次允许发请求的剩余冷却/退避时长（未冷却则返回 0）。
func (p *CLIProfile) AsyncQuotaRemaining() time.Duration {
	if p == nil || p.UsesWebADC() || CLIAsyncAllocDisabled() || p.QuotaProject() == "" {
		return 0
	}
	return AsyncQuotaRemaining(p.home)
}

// SetOnQuotaProjectStale 注册配额项目运行时失效（HTTP 403/404 触发降级）时的可选回调。
func (p *CLIProfile) SetOnQuotaProjectStale(fn func(projectID, reason string)) {
	if p == nil {
		return
	}
	p.quotaMu.Lock()
	p.onQuotaStale = fn
	p.quotaMu.Unlock()
}

func (p *CLIProfile) invalidateQuotaProject(staleProjectID, reason string) {
	if p == nil {
		return
	}
	p.quotaMu.Lock()
	if p.quotaProject == staleProjectID {
		p.quotaProject = ""
	}
	cb := p.onQuotaStale
	parent := p.quotaParent
	p.quotaMu.Unlock()
	if parent != nil {
		parent.quotaMu.Lock()
		if parent.quotaProject == staleProjectID {
			parent.quotaProject = ""
		}
		if cb == nil {
			cb = parent.onQuotaStale
		}
		parent.quotaMu.Unlock()
	}
	if cb != nil {
		cb(staleProjectID, reason)
	}
}

func (p *CLIProfile) copyQuotaConfigTo(dst *CLIProfile) {
	if p == nil || dst == nil {
		return
	}
	p.quotaMu.RLock()
	qp := p.quotaProject
	cb := p.onQuotaStale
	p.quotaMu.RUnlock()
	dst.quotaMu.Lock()
	dst.quotaProject = qp
	dst.onQuotaStale = cb
	dst.quotaParent = p
	dst.quotaMu.Unlock()
}

func (p *CLIProfile) defaultProxyConfig() (string, error) {
	p.proxyMu.RLock()
	defer p.proxyMu.RUnlock()
	return p.defaultProxy, p.defaultProxyErr
}

func (p *CLIProfile) currentDefaultProxy() string {
	p.proxyMu.RLock()
	defer p.proxyMu.RUnlock()
	return p.defaultProxy
}

func (p *CLIProfile) UsesWebADC() bool { return p.webADC != "" }

// SetDefaultProxy 配置原生命令行默认出口代理（当未传入单次多区域代理桥时生效）。
// 复用 sanitizeCLIProxyURL 严格校验协议、主机名非空与云元数据黑名单；空串清空配置，非法值保留旧记录供诊断，阻止新建与复用默认隧道。
func (p *CLIProfile) SetDefaultProxy(proxyURL string) error {
	if p == nil {
		return errors.New("未初始化命令行环境")
	}
	validated, err := ValidateCLIProxy(proxyURL)
	p.proxyMu.Lock()
	defer p.proxyMu.Unlock()
	p.defaultProxyErr = err
	if err == nil {
		p.defaultProxy = validated
	}
	return err
}

// ValidateCLIProxy 在读取默认出口和构造命令时统一检查配置。
func ValidateCLIProxy(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	_, clean, _, err := parseAndValidateOutboundProxyURL(raw)
	return clean, err
}

var (
	cliName            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	cliPrunedSessions  = regexp.MustCompile(`^\[colab\] Pruned [1-9][0-9]* stale local session\(s\)\.$`)
	cliSessionLine     = regexp.MustCompile(`^\[([^\]]+)\]\s+([A-Za-z0-9][A-Za-z0-9_.-]{0,255})\s+\|\s+Hardware:\s*([^|]+?)\s+\|\s+Shape:\s*[^|]+\s+\|\s+Variant:\s*[^|]+$`)
	cliBalance         = regexp.MustCompile(`(?m)^Current balance:\s*([0-9]+(?:\.[0-9]+)?) compute units[ \t]*$`)
	cliRate            = regexp.MustCompile(`(?m)^Usage rate:\s*([0-9]+(?:\.[0-9]+)?)/hr[ \t]*$`)
	cliCount           = regexp.MustCompile(`(?m)^Active assignments:\s*(\d+)[ \t]*$`)
	cliAssignHTTPError = regexp.MustCompile(`(?m)^(?:colab_cli\.client\.)?ColabRequestError:\s+Failed to issue request (GET|POST)\s+https://colab\.research\.google\.com/tun/m/assign(?:\?[a-zA-Z0-9%_=&.\s+-]*)?:\s*(?i:(Too\s+Many\s+Requests|Unauthorized|Forbidden))(?:[ \t]*\(|[ \t]*\r?$)`)
	errCLIReply        = errors.New("官方 Colab CLI 未返回可核对的结果")
	errCLINotStarted   = errors.New("未能启动官方 Colab CLI 进程")
	errCLISessionReply = fmt.Errorf("%w：无法确认会话列表，请稍后重试", errCLIReply)
	errCLIWrongSession = errors.New("该 CLI 环境中的会话名称与目标云端实例不匹配")
)

func NewCLIProfile(bin, dir string) (*CLIProfile, error) {
	if bin == "" {
		var err error
		bin, err = exec.LookPath("colab")
		if err != nil {
			return nil, errors.New("未找到官方 Colab CLI 可执行文件")
		}
	}
	if !filepath.IsAbs(bin) || !filepath.IsAbs(dir) {
		return nil, errors.New("请指定官方 Colab CLI 和独立账号环境的绝对路径")
	}
	executable, err := os.Stat(bin)
	if err != nil || !executable.Mode().IsRegular() {
		return nil, errors.New("官方 Colab CLI 可执行文件不可用")
	}
	home, err := os.Lstat(dir)
	if err != nil || !home.IsDir() {
		return nil, errors.New("账号 CLI 环境目录不可用")
	}
	if !privateCLIPath(home) {
		return nil, errors.New("CLI 账号目录须为私有目录，请设置权限为 0700")
	}
	adc, err := cliWebADCPath(dir, home)
	if err != nil {
		return nil, err
	}
	cleanDir := filepath.Clean(dir)
	// 仅在目录可写时幂等关闭官方命令行同步更新检测；测试桩只读目录不阻断加载。
	_ = EnsureCLIUpdateCheckDisabled(cleanDir)
	return &CLIProfile{bin: filepath.Clean(bin), home: cleanDir, webADC: adc}, nil
}

// SetVerifiedIdentity 在上层刚完成同轮身份核验（如不限轮准备阶段）后写入已核验邮箱，
// 避免并发批组在 60 秒缓存到期时重复冷启官方命令行再查一次 whoami。
func (p *CLIProfile) SetVerifiedIdentity(email string) {
	if p == nil {
		return
	}
	clean := strings.TrimSpace(email)
	if clean == "" {
		return
	}
	p.initialIdentity.Store(&clean)
}

func (p *CLIProfile) lock(ctx context.Context) (func(), error) {
	f, err := openCLILockFile(filepath.Join(p.home, ".nexus-operation.lock"))
	if err != nil {
		return nil, errors.New("无法锁定 Colab CLI 环境")
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		acquired, err := tryCLIFileLock(f)
		if err != nil {
			f.Close()
			return nil, errors.New("无法锁定 Colab CLI 环境")
		}
		if acquired {
			return func() { f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
