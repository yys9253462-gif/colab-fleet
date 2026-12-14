package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const maxActiveCLIWebLogins = 8

// CLIWebLoginStart 描述在网页端发起官方 Colab 命令行授权后的状态与谷歌官方授权链接。
type CLIWebLoginStart struct {
	Status        string `json:"status" enum:"awaiting_code,registered,already_registered" doc:"当前授权状态：等待输入授权码、已新登记或已存在"`
	EnvironmentID string `json:"environment_id" doc:"独立 CLI 环境唯一标识"`
	AuthURL       string `json:"auth_url,omitempty" doc:"官方 Colab 命令行生成的谷歌开放授权链接"`
	ExpiresAt     string `json:"expires_at" doc:"当前独立环境有效截止时间（UTC ISO8601）"`
	LoginRevision int    `json:"login_revision" doc:"登录尝试序号"`
	AccountID     string `json:"account_id,omitempty" doc:"完成登记后对应的账号标识"`
	Message       string `json:"message" doc:"中文操作指引或回执"`
}

// CLIWebLoginCancelResult 表示取消并回收网页托管官方命令行授权进程的操作回执。
type CLIWebLoginCancelResult struct {
	OK      bool   `json:"ok" doc:"是否已回收活跃授权会话"`
	Message string `json:"message" doc:"中文状态回执"`
}

type managedCLIWebLogin struct {
	id          string
	session     *colab.CLILoginSession
	finish      func() error
	authURL     string
	expiresAt   string
	expiresTime time.Time
	revision    int

	releaseOnce sync.Once
	released    chan struct{}
}

func (m *managedCLIWebLogin) release() {
	m.releaseOnce.Do(func() {
		defer close(m.released)
		if m.session != nil {
			_ = m.session.Close()
		}
		if m.finish != nil {
			if err := m.finish(); err != nil {
				slog.Warn("回收 CLI 网页托管登录会话状态失败", "environment_id", m.id, "error", colab.RedactSecrets(err.Error()))
			}
		}
	})
	<-m.released
}

// Shutdown 优雅回收本服务托管的全部官方命令行授权子进程与环境锁。
func (s *Service) Shutdown() {
	s.ShutdownCLIWebLogins()
}

// ShutdownCLIWebLogins 终止并清理所有正在等待网页提交授权码的官方命令行子进程。
func (s *Service) ShutdownCLIWebLogins() {
	s.cliWebMu.Lock()
	active := make([]*managedCLIWebLogin, 0, len(s.cliWebSessions))
	for id, item := range s.cliWebSessions {
		active = append(active, item)
		delete(s.cliWebSessions, id)
	}
	s.cliWebMu.Unlock()

	for _, item := range active {
		item.release()
	}
}

func (s *Service) pruneDeadCLIWebLogins() {
	now := s.now()
	s.cliWebMu.Lock()
	var dead []*managedCLIWebLogin
	for id, item := range s.cliWebSessions {
		if !item.session.Alive() || !item.expiresTime.After(now) {
			dead = append(dead, item)
			delete(s.cliWebSessions, id)
		}
	}
	s.cliWebMu.Unlock()
	for _, item := range dead {
		item.release()
	}
}

// StartCLIWebLogin 在后端隔离启动官方 Colab 命令行登录进程，并直接返回谷歌官方授权链接给网页端展示。
func (s *Service) StartCLIWebLogin(ctx context.Context, id string, forceRestart bool) (CLIWebLoginStart, error) {
	var out CLIWebLoginStart
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return out, fmt.Errorf("%w：请切换到真实云端模式后再发起官方原生授权", ErrConflict)
	}
	if !cliEnvironmentID.MatchString(id) {
		return out, ErrNotFound
	}
	s.pruneDeadCLIWebLogins()

	record, err := readCLIEnvironment(ctx, s.store.SQL, id)
	if err != nil {
		return out, err
	}
	if record.status == "registered" || record.status == "already_registered" {
		if record.accountID == "" {
			return out, ErrNotFound
		}
		comp := record.completion()
		return CLIWebLoginStart{
			Status:        comp.Status,
			EnvironmentID: id,
			ExpiresAt:     record.expires,
			LoginRevision: record.revision,
			AccountID:     comp.AccountID,
			Message:       comp.Message,
		}, nil
	}

	now := s.now()
	expiresTime, parseErr := time.Parse(time.RFC3339, record.expires)
	if record.status == "expired" || record.expires <= formatISOUTC(now) || (parseErr == nil && !expiresTime.After(now)) {
		_, _ = s.CancelCLIWebLogin(ctx, id)
		_ = s.cleanupCLIEnvironments(ctx)
		return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
	}
	if parseErr != nil {
		expiresTime = now.Add(colab.DefaultCLILoginSessionTTL)
	}

	// 检查内存是否已有同环境的活跃托管会话。
	var toRelease *managedCLIWebLogin
	s.cliWebMu.Lock()
	if existing, ok := s.cliWebSessions[id]; ok {
		if !forceRestart && existing.session.Alive() && existing.expiresTime.After(now) {
			resp := CLIWebLoginStart{
				Status:        "awaiting_code",
				EnvironmentID: id,
				AuthURL:       existing.authURL,
				ExpiresAt:     existing.expiresAt,
				LoginRevision: existing.revision,
				Message:       "官方谷歌授权链接已就绪，请打开链接同意后将一次性授权码粘贴回本页。",
			}
			s.cliWebMu.Unlock()
			return resp, nil
		}
		toRelease = existing
		delete(s.cliWebSessions, id)
	}
	// 在锁内预占名额：检查与插入之间要拉起官方 CLI 子进程，若只读计数，并发发起会突破上限。
	if len(s.cliWebSessions)+s.cliWebReserved >= maxActiveCLIWebLogins {
		s.cliWebMu.Unlock()
		if toRelease != nil {
			toRelease.release()
		}
		return out, fmt.Errorf("%w：当前同时进行中的网页授权会话过多，请先完成或取消已有窗口后再试", ErrConflict)
	}
	s.cliWebReserved++
	s.cliWebMu.Unlock()
	reserved := true
	releaseReservation := func() {
		if reserved {
			reserved = false
			s.cliWebReserved--
		}
	}
	defer func() {
		s.cliWebMu.Lock()
		releaseReservation()
		s.cliWebMu.Unlock()
	}()

	if toRelease != nil {
		toRelease.release()
	}

	bin, err := cliExecutable()
	if err != nil {
		return out, err
	}

	ttl := expiresTime.Sub(now)
	if ttl < 60*time.Second {
		if _, err := s.store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status='pending' AND login_revision=? AND expires_at=?`, id, record.revision, record.expires); err != nil {
			return out, err
		}
		_, _ = s.CancelCLIWebLogin(ctx, id)
		_ = s.cleanupCLIEnvironments(ctx)
		return out, fmt.Errorf("%w：CLI 登录环境剩余有效期不足 60 秒，请重新创建登录环境", ErrConflict)
	}
	if ttl > colab.DefaultCLILoginSessionTTL {
		ttl = colab.DefaultCLILoginSessionTTL
	}

	dir, finish, err := beginCLIProfileLoginAt(ctx, s.store, s.settings.DataDir, id, now)
	if err != nil {
		return out, err
	}

	profile, err := colab.NewCLIProfile(bin, dir)
	if err != nil {
		if finishErr := finish(); finishErr != nil {
			slog.Warn("初始化 CLI 环境失败后归位状态失败", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		return out, err
	}
	// 原生命令行网页登录尚无账号独立代理，统一注入面板加密存储的系统默认出口代理；默认代理异常时严阻直连。
	sysProxy, proxyErr := s.resolveSystemDefaultProxy(ctx)
	if proxyErr != nil {
		if finishErr := finish(); finishErr != nil {
			slog.Warn("默认代理校验失败后归位 CLI 环境状态失败", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		return out, proxyErr
	}
	profile.SetDefaultProxy(sysProxy)

	session, err := profile.StartWebLogin(ctx, ttl)
	if err != nil {
		if finishErr := finish(); finishErr != nil {
			slog.Warn("启动 CLI 网页登录失败后归位状态失败", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		return out, err
	}

	// 若该独立环境本身已经完成登录，直接释放会话并走标准登记与同步。
	if _, already := session.AlreadyAuthorized(); already {
		_ = session.Close()
		if finishErr := finish(); finishErr != nil {
			slog.Warn("CLI 环境已授权分支归位状态失败，后续将由核验探锁兜底", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		comp, compErr := s.completeCLIEnvironment(ctx, id)
		if compErr != nil {
			return out, compErr
		}
		if comp.Status == "registered" || comp.Status == "already_registered" {
			latest, _ := readCLIEnvironment(ctx, s.store.SQL, id)
			return CLIWebLoginStart{
				Status:        comp.Status,
				EnvironmentID: id,
				ExpiresAt:     record.expires,
				LoginRevision: latest.revision,
				AccountID:     comp.AccountID,
				Message:       comp.Message,
			}, nil
		}
		return out, errors.New("官方命令行身份校验尚未就绪，请重试生成授权链接")
	}

	latest, _ := readCLIEnvironment(ctx, s.store.SQL, id)
	revision := latest.revision
	if revision <= 0 {
		revision = record.revision + 1
	}

	managed := &managedCLIWebLogin{
		id:          id,
		session:     session,
		finish:      finish,
		authURL:     session.AuthURL(),
		expiresAt:   record.expires,
		expiresTime: expiresTime,
		revision:    revision,
		released:    make(chan struct{}),
	}

	s.cliWebMu.Lock()
	if s.cliWebSessions == nil {
		s.cliWebSessions = make(map[string]*managedCLIWebLogin)
	}
	if prev, exists := s.cliWebSessions[id]; exists && prev.session.Alive() {
		// 并发防御：若同环境已由另一并发请求成功创建，则释放本实例并返回先到实例。
		resp := CLIWebLoginStart{
			Status:        "awaiting_code",
			EnvironmentID: id,
			AuthURL:       prev.authURL,
			ExpiresAt:     prev.expiresAt,
			LoginRevision: prev.revision,
			Message:       "官方谷歌授权链接已就绪，请打开链接同意后将一次性授权码粘贴回本页。",
		}
		s.cliWebMu.Unlock()
		managed.release()
		return resp, nil
	}
	s.cliWebSessions[id] = managed
	releaseReservation()
	s.cliWebMu.Unlock()

	// 后台看门狗：当子进程因超时或外部原因自然退出时，自动回收表项与文件锁并归位环境状态。
	go func(item *managedCLIWebLogin) {
		<-item.session.Done()
		s.cliWebMu.Lock()
		if cur, ok := s.cliWebSessions[item.id]; ok && cur == item {
			delete(s.cliWebSessions, item.id)
		}
		s.cliWebMu.Unlock()
		item.release()
	}(managed)

	return CLIWebLoginStart{
		Status:        "awaiting_code",
		EnvironmentID: id,
		AuthURL:       managed.authURL,
		ExpiresAt:     managed.expiresAt,
		LoginRevision: managed.revision,
		Message:       "官方谷歌授权链接已生成，请打开链接同意后复制一次性授权码并粘贴到下方。",
	}, nil
}

// SubmitCLIWebLoginCode 将网页提交的一次性授权码投递给等待中的官方命令行进程，换证成功后立即登记账号并同步余额。
func (s *Service) SubmitCLIWebLoginCode(ctx context.Context, id, rawCode string) (CLIEnvironmentCompletion, error) {
	var out CLIEnvironmentCompletion
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return out, fmt.Errorf("%w：请切换到真实云端模式", ErrConflict)
	}
	if !cliEnvironmentID.MatchString(id) {
		return out, ErrNotFound
	}

	// 先校验授权码格式；若用户手误粘空或粘入非法字符，直接报错而不终止活着的官方命令行进程。
	cleanCode, parseErr := colab.ExtractCLIAuthCode(rawCode)
	if parseErr != nil {
		return out, fmt.Errorf("%w：%s", ErrInvalidInput, parseErr.Error())
	}

	s.cliWebMu.Lock()
	managed, ok := s.cliWebSessions[id]
	if ok {
		delete(s.cliWebSessions, id)
	}
	s.cliWebMu.Unlock()

	if !ok || managed == nil || !managed.session.Alive() {
		if managed != nil {
			managed.release()
		}
		record, err := readCLIEnvironment(ctx, s.store.SQL, id)
		if err != nil {
			return out, err
		}
		if record.status == "registered" || record.status == "already_registered" {
			return record.completion(), nil
		}
		if record.status == "expired" || record.expires <= formatISOUTC(s.now()) {
			_ = s.cleanupCLIEnvironments(ctx)
			return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
		}
		return out, fmt.Errorf("%w：当前官方授权会话已超时或未启动，请点击「重新生成链接」后再试", ErrConflict)
	}

	_, submitErr := managed.session.SubmitCode(ctx, cleanCode)
	// 无论换证成败，必须立刻释放子进程、操作锁及环境租约锁，确保状态回到 pending 以便重试或登记。
	managed.release()

	if submitErr != nil {
		switch {
		case errors.Is(submitErr, colab.ErrCLILoginNetwork):
			return out, submitErr
		case errors.Is(submitErr, colab.ErrCLILoginInvalidCode):
			return out, fmt.Errorf("%w：%s", ErrInvalidInput, submitErr.Error())
		case errors.Is(submitErr, colab.ErrCLILoginSessionClosed):
			return out, fmt.Errorf("%w：%s", ErrConflict, submitErr.Error())
		default:
			msg := strings.TrimSpace(colab.RedactSecrets(submitErr.Error()))
			if msg == "" {
				msg = "官方命令行换取登录凭据失败，请重新生成授权链接后再试"
			}
			return out, fmt.Errorf("%w：%s", ErrInvalidInput, msg)
		}
	}

	// 官方命令行已把凭据落盘到隔离目录密钥环，立即执行标准核验、入库与余额同步。
	return s.completeCLIEnvironment(ctx, id)
}

// CancelCLIWebLogin 主动终止并清理指定环境的网页托管官方命令行授权进程。
func (s *Service) CancelCLIWebLogin(_ context.Context, id string) (CLIWebLoginCancelResult, error) {
	if !cliEnvironmentID.MatchString(id) {
		return CLIWebLoginCancelResult{}, ErrNotFound
	}
	s.cliWebMu.Lock()
	managed, ok := s.cliWebSessions[id]
	if ok {
		delete(s.cliWebSessions, id)
	}
	s.cliWebMu.Unlock()

	if ok && managed != nil {
		managed.release()
		return CLIWebLoginCancelResult{OK: true, Message: "已关闭并回收官方授权会话"}, nil
	}
	return CLIWebLoginCancelResult{OK: true, Message: "当前没有进行中的网页托管授权会话"}, nil
}
