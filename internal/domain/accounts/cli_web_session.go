package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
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

	submitting   bool
	cancelled    bool
	submitCancel context.CancelFunc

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

// Shutdown 优雅回收本服务托管的全部官方命令行授权子进程、环境锁与后台静默配额引导协程。
func (s *Service) Shutdown() {
	s.shutdownAsyncQuotaBackground()
	s.ShutdownCLIWebLogins()
}

func (s *Service) removeManagedCLIWebLogin(item *managedCLIWebLogin) {
	if item == nil {
		return
	}
	s.cliWebMu.Lock()
	if cur, ok := s.cliWebSessions[item.id]; ok && cur == item {
		delete(s.cliWebSessions, item.id)
	}
	s.cliWebMu.Unlock()
}

// ShutdownCLIWebLogins 终止并清理所有正在等待授权码或正在换证中的官方命令行子进程。
func (s *Service) ShutdownCLIWebLogins() {
	s.cliWebMu.Lock()
	active := make([]*managedCLIWebLogin, 0, len(s.cliWebSessions))
	cancels := make([]context.CancelFunc, 0, len(s.cliWebSessions))
	for _, item := range s.cliWebSessions {
		item.cancelled = true
		if item.submitCancel != nil {
			cancels = append(cancels, item.submitCancel)
		}
		active = append(active, item)
	}
	s.cliWebMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, item := range active {
		item.release()
		s.removeManagedCLIWebLogin(item)
	}
}

func (s *Service) pruneDeadCLIWebLogins() {
	now := s.now()
	s.cliWebMu.Lock()
	var dead []*managedCLIWebLogin
	var cancels []context.CancelFunc
	for _, item := range s.cliWebSessions {
		expired := !item.expiresTime.After(now)
		if expired || (!item.submitting && !item.session.Alive()) {
			if expired {
				item.cancelled = true
				if item.submitCancel != nil {
					cancels = append(cancels, item.submitCancel)
				}
			}
			dead = append(dead, item)
		}
	}
	s.cliWebMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for _, item := range dead {
		item.release()
		s.removeManagedCLIWebLogin(item)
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
	var toCancel context.CancelFunc
	var replaceTarget *managedCLIWebLogin
	reusedSlot := false
	s.cliWebMu.Lock()
	if existing, ok := s.cliWebSessions[id]; ok {
		if existing.submitting {
			if !forceRestart {
				s.cliWebMu.Unlock()
				return out, fmt.Errorf("%w：当前官方授权会话正在换取凭据，请稍候或先取消后再试", ErrConflict)
			}
			if !existing.cancelled {
				reusedSlot = true
			}
			replaceTarget = existing
		} else if !forceRestart && !existing.cancelled && existing.session.Alive() && existing.expiresTime.After(now) {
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
		} else {
			if !existing.cancelled {
				reusedSlot = true
			}
			replaceTarget = existing
		}
	}
	// 在锁内预占名额：检查与插入之间要拉起官方 CLI 子进程，若只读计数，并发发起会突破上限；
	// 在途换证会话保留在 cliWebSessions 中并计入上限，替换同环境旧会话时复用其名额。
	// 仅在并发上限校验通过并成功预占名额后，才标记并销毁既有会话，避免超限 409 时误杀原活跃会话。
	activeCount := len(s.cliWebSessions) + s.cliWebReserved
	if reusedSlot {
		activeCount--
	}
	if activeCount >= maxActiveCLIWebLogins {
		s.cliWebMu.Unlock()
		return out, fmt.Errorf("%w：当前同时进行中的网页授权会话过多，请先完成或取消已有窗口后再试", ErrConflict)
	}
	s.cliWebReserved++
	if replaceTarget != nil {
		replaceTarget.cancelled = true
		toCancel = replaceTarget.submitCancel
		toRelease = replaceTarget
	}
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

	if toCancel != nil {
		toCancel()
	}
	if toRelease != nil {
		toRelease.release()
		s.removeManagedCLIWebLogin(toRelease)
	}

	bin, err := cliExecutable()
	if err != nil {
		return out, err
	}

	ttl := expiresTime.Sub(now)
	if ttl < 60*time.Second {
		_, _ = s.CancelCLIWebLogin(ctx, id)
		if err := s.expireShortCLIEnvironment(ctx, record.alias); err != nil {
			return out, err
		}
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
	// 定向重授权优先沿用目标账号专属出口代理，新号接入统一注入面板加密存储的系统默认出口代理；代理异常时严阻直连。
	sysProxy, proxyErr := s.resolveCLIEnvironmentProxy(ctx, record.accountID)
	if proxyErr != nil {
		if finishErr := finish(); finishErr != nil {
			slog.Warn("默认代理校验失败后归位 CLI 环境状态失败", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		return out, proxyErr
	}
	if e := profile.SetDefaultProxy(sysProxy); e != nil {
		return out, errors.Join(e, finish())
	}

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

	latest, latestErr := readCLIEnvironment(ctx, s.store.SQL, id)
	if latestErr != nil || latest.status == "expired" {
		_ = session.Close()
		if finishErr := finish(); finishErr != nil {
			slog.Warn("CLI 环境在启动网页授权期间已失效，释放登录锁失败", "environment_id", id, "error", colab.RedactSecrets(finishErr.Error()))
		}
		if latestErr == nil && latest.status == "expired" {
			if cleanErr := s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), id); cleanErr != nil {
				slog.Warn("启动网页授权检出环境过期后回收目录失败，将等待后续清理", "environment_id", id, "error", colab.RedactSecrets(cleanErr.Error()))
			}
		}
		if errors.Is(latestErr, ErrNotFound) || latest.status == "expired" {
			return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
		}
		return out, latestErr
	}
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
	beforeHook := s.cliWebBeforeRegisterHook
	s.cliWebMu.Unlock()
	if beforeHook != nil {
		beforeHook(id)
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

	// 写入 cliWebSessions 后复查一次环境未过期，封死 readCLIEnvironment 与登记内存表之间并发删号导致 CancelCLIWebLogin 扑空的微窗口。
	postCheck, postErr := readCLIEnvironment(context.WithoutCancel(ctx), s.store.SQL, id)
	if postErr != nil || postCheck.status == "expired" {
		s.cliWebMu.Lock()
		managed.cancelled = true
		s.cliWebMu.Unlock()
		managed.release()
		s.removeManagedCLIWebLogin(managed)
		if postErr == nil && postCheck.status == "expired" {
			if cleanErr := s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), id); cleanErr != nil {
				slog.Warn("登记网页授权会话后复查环境过期并回收目录失败，将等待后续清理", "environment_id", id, "error", colab.RedactSecrets(cleanErr.Error()))
			}
		}
		if errors.Is(postErr, ErrNotFound) || postCheck.status == "expired" {
			return out, fmt.Errorf("%w：CLI 登录环境已过期，请重新创建", ErrConflict)
		}
		return out, postErr
	}

	// 后台看门狗：当空闲等待中的子进程因超时或外部原因自然退出时，先释放锁并归位状态，再移除映射表项。
	go func(item *managedCLIWebLogin) {
		<-item.session.Done()
		s.cliWebMu.Lock()
		submitting := item.submitting
		s.cliWebMu.Unlock()
		if submitting {
			return
		}
		item.release()
		s.removeManagedCLIWebLogin(item)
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

	var submitCtx context.Context
	var submitCancel context.CancelFunc
	s.cliWebMu.Lock()
	managed, ok := s.cliWebSessions[id]
	if ok && managed != nil {
		if managed.cancelled {
			s.cliWebMu.Unlock()
			managed.release()
			s.removeManagedCLIWebLogin(managed)
			return out, fmt.Errorf("%w：当前官方授权会话已取消，请重新生成授权链接", ErrConflict)
		}
		if managed.submitting {
			s.cliWebMu.Unlock()
			return out, fmt.Errorf("%w：当前授权会话正在提交授权码换证中，请勿重复提交", ErrConflict)
		}
		if !managed.session.Alive() {
			s.cliWebMu.Unlock()
			managed.release()
			s.removeManagedCLIWebLogin(managed)
			ok = false
			managed = nil
		} else {
			submitCtx, submitCancel = context.WithCancel(ctx)
			managed.submitting = true
			managed.submitCancel = submitCancel
			s.cliWebMu.Unlock()
		}
	} else {
		s.cliWebMu.Unlock()
	}

	if !ok || managed == nil {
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

	defer submitCancel()
	_, submitErr := managed.session.SubmitCode(submitCtx, cleanCode)
	// 无论换证成败，必须先释放子进程、操作锁及环境租约锁，再从活跃映射中移除，确保取消与优雅停服全程可追踪并等待回收。
	managed.release()
	s.cliWebMu.Lock()
	wasCancelled := managed.cancelled
	managed.submitCancel = nil
	if cur, exists := s.cliWebSessions[id]; exists && cur == managed {
		delete(s.cliWebSessions, id)
	}
	s.cliWebMu.Unlock()

	if wasCancelled {
		return out, fmt.Errorf("%w：当前官方授权会话已取消，请重新生成授权链接", ErrConflict)
	}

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

// CancelCLIWebLogin 主动终止并清理指定环境的网页托管官方命令行授权进程（含在途换证中进程）。
func (s *Service) CancelCLIWebLogin(_ context.Context, id string) (CLIWebLoginCancelResult, error) {
	if !cliEnvironmentID.MatchString(id) {
		return CLIWebLoginCancelResult{}, ErrNotFound
	}
	var cancel context.CancelFunc
	s.cliWebMu.Lock()
	managed, ok := s.cliWebSessions[id]
	if ok && managed != nil {
		managed.cancelled = true
		cancel = managed.submitCancel
	}
	s.cliWebMu.Unlock()

	if ok && managed != nil {
		if cancel != nil {
			cancel()
		}
		managed.release()
		s.removeManagedCLIWebLogin(managed)
		return CLIWebLoginCancelResult{OK: true, Message: "已关闭并回收官方授权会话"}, nil
	}
	return CLIWebLoginCancelResult{OK: true, Message: "当前没有进行中的网页托管授权会话"}, nil
}

// tryExpireIdleCLIEnvironment 在同名待完成环境处于闲置 pending 状态（无活跃网页托管登录且未持 .login.lock）时将其原子标记为 expired 并清理物理目录。
func (s *Service) tryExpireIdleCLIEnvironment(ctx context.Context, id string) bool {
	if !cliEnvironmentID.MatchString(id) {
		return false
	}
	s.cliWebMu.Lock()
	_, activeWeb := s.cliWebSessions[id]
	s.cliWebMu.Unlock()
	if activeWeb {
		return false
	}
	dir, err := checkedCLIProfile(s.settings.DataDir, id)
	if err != nil {
		return false
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(dir + ".login.lock")
	if err != nil || !ok {
		return false
	}
	var affected int64
	execErr := db.RunWithRetry(ctx, 5, func() error {
		res, e := s.store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status='pending'`, id)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		affected = n
		return e
	})
	_ = lease.Close()
	if execErr != nil || affected == 0 {
		return false
	}
	_ = s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), id)
	return true
}

// CancelCLIEnvironment 终止指定待完成 CLI 环境的活跃网页授权进程、将其状态废除为 expired 并安全回收临时目录。
func (s *Service) CancelCLIEnvironment(ctx context.Context, id string) error {
	if !cliEnvironmentID.MatchString(id) {
		return ErrNotFound
	}
	_, _ = s.CancelCLIWebLogin(ctx, id)
	var status string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT result_status FROM cli_account_environments WHERE id = ?`, id).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if status == "registered" {
		return fmt.Errorf("%w：该 CLI 环境已绑定正式账号，不可取消", ErrConflict)
	}
	if status != "expired" {
		if err := db.RunWithRetry(ctx, 5, func() error {
			_, e := s.store.SQL.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND result_status IN ('pending','authenticating')`, id)
			return e
		}); err != nil {
			return err
		}
	}
	_ = s.cleanupExpiredCLIEnvironment(context.WithoutCancel(ctx), id)
	return nil
}
