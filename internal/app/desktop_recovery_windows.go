package app

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

// 仅读取已经初始化的库，不允许回滚检查本身触发迁移。
func desktopSchema(ctx context.Context, name string) ([]int64, error) {
	if info, err := os.Lstat(name); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("数据库文件不完整或路径已改变")
	}
	s, err := db.OpenExisting(ctx, name, "", true)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	var check string
	if err = s.Reader().QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		return nil, errors.New("数据库未通过完整性检查")
	}
	rows, err := s.Reader().QueryContext(ctx, "SELECT version_id FROM goose_db_version WHERE is_applied=TRUE ORDER BY version_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []int64
	for rows.Next() {
		var v int64
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

// isValidZeroFrameWAL 依据 SQLite 官方预写日志（WAL）文件格式校验 32 字节头魔数、版本、页大小与累加校验和，
// 仅在 WAL 头完全合法且确实不存在有效新帧（纯 32 字节 0 帧，或 RESTART 检查点后首帧 salt 已切换的旧空间）时返回 true。
func isValidZeroFrameWAL(walPath string) bool {
	f, err := os.Open(walPath)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 32 {
		return false
	}
	var hdr [32]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	magic := binary.BigEndian.Uint32(hdr[0:4])
	var bigEndianChecksum bool
	switch magic {
	case 0x377f0682:
		bigEndianChecksum = false
	case 0x377f0683:
		bigEndianChecksum = true
	default:
		return false
	}
	// SQLite WAL 格式版本号固定为 3007000。
	if binary.BigEndian.Uint32(hdr[4:8]) != 3007000 {
		return false
	}
	pageSize := binary.BigEndian.Uint32(hdr[8:12])
	if pageSize < 512 || pageSize > 65536 || (pageSize&(pageSize-1)) != 0 {
		return false
	}
	var s0, s1 uint32
	for off := 0; off < 24; off += 8 {
		var x0, x1 uint32
		if bigEndianChecksum {
			x0 = binary.BigEndian.Uint32(hdr[off : off+4])
			x1 = binary.BigEndian.Uint32(hdr[off+4 : off+8])
		} else {
			x0 = binary.LittleEndian.Uint32(hdr[off : off+4])
			x1 = binary.LittleEndian.Uint32(hdr[off+4 : off+8])
		}
		s0 += x0 + s1
		s1 += x1 + s0
	}
	if s0 != binary.BigEndian.Uint32(hdr[24:28]) || s1 != binary.BigEndian.Uint32(hdr[28:32]) {
		return false
	}
	// 纯 32 字节头即标准 0 帧 WAL。
	if info.Size() == 32 {
		return true
	}
	// 大于 32 字节时，仅当存在完整首帧且首帧 salt 与头 salt 不同（RESTART 检查点遗留旧空间）才视为合法 0 帧。
	frameSize := int64(24) + int64(pageSize)
	if info.Size() < 32+frameSize {
		return false
	}
	var frameHdr [24]byte
	if _, err := io.ReadFull(f, frameHdr[:]); err != nil {
		return false
	}
	headerSalt1 := binary.BigEndian.Uint32(hdr[16:20])
	headerSalt2 := binary.BigEndian.Uint32(hdr[20:24])
	frameSalt1 := binary.BigEndian.Uint32(frameHdr[8:12])
	frameSalt2 := binary.BigEndian.Uint32(frameHdr[12:16])
	return frameSalt1 != headerSalt1 || frameSalt2 != headerSalt2
}

// 崩溃后已提交的写入或迁移可能只在 WAL 中。让 SQLite 在副本上重建共享索引、
// 恢复事务并检查日志，绝不在活动库或隔离现场上执行检查点或迁移。
func desktopDatabaseCompatible(ctx context.Context, file, backup string, old []int64, wal, journal bool) (bool, error) {
	if wal || journal {
		dir, err := os.MkdirTemp(backup, "check-*")
		if err != nil {
			return false, err
		}
		defer os.RemoveAll(dir)
		probe := filepath.Join(dir, "probe.db")
		for _, suffix := range []string{"", "-wal", "-journal"} {
			if suffix == "-wal" && !wal || suffix == "-journal" && !journal {
				continue
			}
			if err := copyDesktopFile(file+suffix, probe+suffix); err != nil {
				return false, fmt.Errorf("无法创建数据库检查副本：%w", err)
			}
		}
		validZeroFrame := false
		if wal {
			// 在打开副本执行检查点前核验原始 WAL 头与帧盐，区分合法 0 帧 WAL 与损坏 WAL 头。
			validZeroFrame = isValidZeroFrameWAL(probe + "-wal")
		}
		s, err := db.OpenExisting(ctx, probe, "", false)
		if err != nil {
			return false, ctx.Err()
		}
		if wal {
			// SQLite 会忽略损坏的 WAL 头，不能仅凭主库可读就判定日志有效；
			// 仅当 WAL 头经独立校验确认合法 0 帧时，才允许 busy=0, frames=0, saved=0 通过检查。
			var busy, frames, saved int
			err = s.SQL.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &frames, &saved)
			if err != nil || busy != 0 || frames != saved || (frames <= 0 && !validZeroFrame) {
				_ = s.Close()
				return false, ctx.Err()
			}
		}
		if err = s.Close(); err != nil {
			return false, err
		}
		file = probe
	}
	current, err := desktopSchema(ctx, file)
	return err == nil && slices.Equal(current, old), ctx.Err()
}

const (
	desktopRollbackPendingFileName = "rollback-pending.json"
	desktopRollbackPhaseIsolating  = "isolating_db"
	desktopRollbackPhaseIsolated   = "db_isolated"
	desktopRollbackPhaseDBRestored = "db_restored"
	desktopRollbackPhaseExeDone    = "exe_restored"
	desktopRollbackPhaseFailed     = "rollback_failed"
)

// errDesktopSimulatedCrash 仅用于故障注入测试模拟硬终止/断电（阻止走内存撤回逻辑，真实保留崩溃磁盘现场）。
var errDesktopSimulatedCrash = errors.New("模拟桌面恢复进程硬终止")

// desktopRecoveryFaultHook 仅在包内单测注入各关键阶段崩溃点，生产环境恒为 nil。
var desktopRecoveryFaultHook func(stage string) error

func triggerDesktopRecoveryFault(stage string) error {
	if desktopRecoveryFaultHook != nil {
		return desktopRecoveryFaultHook(stage)
	}
	return nil
}

// desktopRollbackFileDigest 记录隔离前活动库及其附属日志的完整摘要，杜绝仅凭 quick_check 判定完整性。
type desktopRollbackFileDigest struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// desktopRollbackPendingRecord 是持久化在可信数据目录与隔离目录中的耐久恢复事务清单。
// 任何文件移动或覆盖发生之前必须先原子落盘并 fsync，供重启门禁确定性判定收敛或阻断（#49）。
type desktopRollbackPendingRecord struct {
	SchemaVersion  int                         `json:"schema_version"`
	Phase          string                      `json:"phase"`
	BackupName     string                      `json:"backup_name,omitempty"`
	QuarantineName string                      `json:"quarantine_name,omitempty"`
	DBFileName     string                      `json:"db_file_name"`
	SnapshotSHA256 string                      `json:"snapshot_sha256,omitempty"`
	OldExeSHA256   string                      `json:"old_exe_sha256,omitempty"`
	NewExeSHA256   string                      `json:"new_exe_sha256,omitempty"`
	Original       []string                    `json:"Original"`
	PlannedFiles   []desktopRollbackFileDigest `json:"planned_files,omitempty"`
	MovedFiles     []string                    `json:"moved_files,omitempty"`
	UpdatedAt      string                      `json:"updated_at"`
}

// desktopDatabaseRestorePlan 封装两阶段数据库恢复预备结果，确保先验签快照并持久化恢复清单，再执行隔离与替换。
type desktopDatabaseRestorePlan struct {
	needed         bool
	file           string
	dataDir        string
	backupDir      string
	dir            string
	stage          string
	snapshotSHA256 string
	oldExeSHA256   string
	newExeSHA256   string
	planned        []desktopRollbackFileDigest
	plannedPaths   []string
	moved          []string
	pending        string
	topPending     string
}

func sha256RegularDesktopFile(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("目标文件类型异常")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// writeDesktopJSONAtomicSync 将结构化恢复清单写入同目录临时文件并 fsync，再经 Windows 写穿原子替换落盘。
func writeDesktopJSONAtomicSync(path string, payload any) error {
	dir := filepath.Dir(path)
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".rollback-pending-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	fromPtr, err := windows.UTF16PtrFromString(tmpName)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	var moveErr error
	for i := 0; i < 20; i++ {
		moveErr = windows.MoveFileEx(fromPtr, toPtr, flags)
		if moveErr == nil {
			cleanupTmp = false
			return nil
		}
		if !isWindowsFileBusy(moveErr) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	return moveErr
}

func isSafeSinglePathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, `/\:`) {
		return false
	}
	return filepath.Base(seg) == seg
}

func (p *desktopDatabaseRestorePlan) setExecutableDigests(oldExePath, newExePath string) error {
	if p == nil || !p.needed {
		return nil
	}
	if strings.TrimSpace(oldExePath) != "" {
		sum, _, err := sha256RegularDesktopFile(oldExePath)
		if err != nil {
			return fmt.Errorf("校验旧版程序摘要失败：%w", err)
		}
		p.oldExeSHA256 = sum
	}
	if strings.TrimSpace(newExePath) != "" {
		if sum, _, err := sha256RegularDesktopFile(newExePath); err == nil {
			p.newExeSHA256 = sum
		}
	}
	return nil
}

// persistPendingState 在每个关键阶段转换前后原子落盘并 fsync 恢复事务清单。
// 隔离目录内的清单与可信数据目录顶层门禁标记同步维护，且仅写入单段相对目录名，绝不信任外部路径。
func (p *desktopDatabaseRestorePlan) persistPendingState(phase string) error {
	if p == nil || p.dir == "" {
		return nil
	}
	backupName := ""
	if p.backupDir != "" {
		backupName = filepath.Base(p.backupDir)
	}
	quarantineName := filepath.Base(p.dir)
	original := p.plannedPaths
	if len(original) == 0 {
		original = p.moved
	}
	movedNames := make([]string, 0, len(p.moved))
	for _, m := range p.moved {
		movedNames = append(movedNames, filepath.Base(m))
	}
	record := desktopRollbackPendingRecord{
		SchemaVersion:  2,
		Phase:          phase,
		BackupName:     backupName,
		QuarantineName: quarantineName,
		DBFileName:     filepath.Base(p.file),
		SnapshotSHA256: p.snapshotSHA256,
		OldExeSHA256:   p.oldExeSHA256,
		NewExeSHA256:   p.newExeSHA256,
		Original:       append([]string(nil), original...),
		PlannedFiles:   append([]desktopRollbackFileDigest(nil), p.planned...),
		MovedFiles:     movedNames,
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
	}
	quarantinePending := filepath.Join(p.dir, desktopRollbackPendingFileName)
	if err := writeDesktopJSONAtomicSync(quarantinePending, record); err != nil {
		return err
	}
	p.pending = quarantinePending
	if p.dataDir != "" && backupName != "" && isSafeSinglePathSegment(backupName) && isSafeSinglePathSegment(quarantineName) {
		updatesRoot := filepath.Join(p.dataDir, "desktop-updates")
		if regularLocalPath(updatesRoot, true) {
			topPath := filepath.Join(updatesRoot, desktopRollbackPendingFileName)
			if err := writeDesktopJSONAtomicSync(topPath, record); err != nil {
				return err
			}
			p.topPending = topPath
		}
	}
	return nil
}

func (p *desktopDatabaseRestorePlan) markExeRestored() error {
	if p == nil || !p.needed {
		return nil
	}
	if err := triggerDesktopRecoveryFault("after_replace_exe"); err != nil {
		return err
	}
	return p.persistPendingState(desktopRollbackPhaseExeDone)
}

func (p *desktopDatabaseRestorePlan) finish() {
	if p == nil {
		return
	}
	if err := triggerDesktopRecoveryFault("before_finish_clear_pending"); err != nil {
		return
	}
	if p.topPending != "" {
		_ = os.Remove(p.topPending)
		p.topPending = ""
	}
	if p.pending != "" {
		_ = os.Remove(p.pending)
		p.pending = ""
	}
}

func (p *desktopDatabaseRestorePlan) cleanup() {
	if p == nil || p.stage == "" {
		return
	}
	_ = os.Remove(p.stage)
}

func (p *desktopDatabaseRestorePlan) rollbackMoved(cause error) error {
	if p == nil {
		return cause
	}
	// 故障注入模拟硬终止/断电时禁止执行内存撤回，保留真实崩溃磁盘现场供门禁检验。
	if errors.Is(cause, errDesktopSimulatedCrash) {
		return cause
	}
	// 逆序恢复，先放回原主库，再恢复与其匹配的日志。程序仍为新版时不能给旧快照配上新版日志。
	for _, name := range slices.Backward(p.moved) {
		if e := renameDesktopFileWithRetry(filepath.Join(p.dir, filepath.Base(name)), name, 25, 40*time.Millisecond); e != nil {
			_ = p.persistPendingState(desktopRollbackPhaseFailed)
			return errors.Join(cause, fmt.Errorf("数据库现场恢复未完成，请核对 %s：%w", p.dir, e))
		}
	}
	p.moved = nil
	p.finish()
	return cause
}

// 程序未能替换，先撤出刚放入的快照，再按本次实际隔离的清单恢复原现场。
// 若原主库不存在，也须撤出快照，保留原有孤立日志。备份快照始终留在原位。
func (p *desktopDatabaseRestorePlan) undoApplied(cause error) error {
	if p == nil || !p.needed {
		return cause
	}
	if errors.Is(cause, errDesktopSimulatedCrash) {
		return cause
	}
	stage := filepath.Join(p.dir, "restore.db")
	if err := renameDesktopFileWithRetry(p.file, stage, 25, 40*time.Millisecond); err != nil {
		_ = p.persistPendingState(desktopRollbackPhaseFailed)
		return errors.Join(cause, fmt.Errorf("程序未替换，撤回快照失败，请核对 %s：%w", p.dir, err))
	}
	p.stage = stage
	return p.rollbackMoved(cause)
}

// prepareDesktopDatabaseRestore 在不动当前程序与数据文件的前提下校验升级前快照完整性，
// 判断是否需要用干净快照覆盖，并提前拷贝验签待落盘的恢复文件。
func prepareDesktopDatabaseRestore(data, backup string) (*desktopDatabaseRestorePlan, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	file := filepath.Join(data, "nexus_v2.db")
	snapshot := filepath.Join(backup, "nexus_v2.db")
	// 优先验证备份快照本身完整可用；快照无效时直接中止，避免破坏现状或引发程序与数据库版本撕裂。
	old, err := desktopSchema(ctx, snapshot)
	if err != nil {
		return nil, fmt.Errorf("数据库快照无效：%w", err)
	}
	snapshotSHA, _, err := sha256RegularDesktopFile(snapshot)
	if err != nil {
		return nil, fmt.Errorf("计算数据库快照摘要失败：%w", err)
	}
	// 提前校验当前库及全部附属文件类型，防止覆盖或移动符号链接、目录等异常目标。
	var fileExists, wal, journal bool
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, statErr := os.Lstat(file + suffix)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, errors.New("数据库或附属文件类型异常")
		}
		switch suffix {
		case "":
			fileExists = true
		case "-wal":
			wal = info.Size() > 0
		case "-journal":
			journal = info.Size() > 0
		}
	}
	if fileExists {
		compatible, err := desktopDatabaseCompatible(ctx, file, backup, old, wal, journal)
		if err != nil {
			return nil, err
		}
		if compatible {
			return &desktopDatabaseRestorePlan{needed: false, file: file, dataDir: data, backupDir: backup, snapshotSHA256: snapshotSHA}, nil
		}
	}
	dir := filepath.Join(backup, "failed-database")
	if err = os.Mkdir(dir, 0700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		dir, err = os.MkdirTemp(backup, "failed-database-*")
		if err != nil {
			return nil, err
		}
	}
	stage := filepath.Join(dir, "restore.db")
	if err = copyDesktopFile(snapshot, stage); err != nil {
		_ = os.Remove(stage)
		_ = os.Remove(dir)
		return nil, err
	}
	stageSHA, _, shaErr := sha256RegularDesktopFile(stage)
	if shaErr != nil || stageSHA != snapshotSHA {
		_ = os.Remove(stage)
		_ = os.Remove(dir)
		return nil, errors.New("恢复文件摘要校验未通过")
	}
	if versions, verifyErr := desktopSchema(ctx, stage); verifyErr != nil || !slices.Equal(versions, old) {
		_ = os.Remove(stage)
		_ = os.Remove(dir)
		return nil, errors.New("恢复文件校验未通过")
	}
	return &desktopDatabaseRestorePlan{
		needed:         true,
		file:           file,
		dataDir:        data,
		backupDir:      backup,
		dir:            dir,
		stage:          stage,
		snapshotSHA256: snapshotSHA,
	}, nil
}

// apply 严守先持久化清单再移动任何文件的原子顺序（#49）：
// 1）盘点并哈希活动目录现有的主库及全部 sidecar，并在移动第一条文件前原子落盘 + fsync 恢复清单；
// 2）将活动主库及 -wal/-shm/-journal 完整隔离到独立目录并推进清单阶段至 db_isolated；
// 3）将已验签的干净快照原子落盘为活动主库并推进清单阶段至 db_restored。
func (p *desktopDatabaseRestorePlan) apply() error {
	if p == nil || !p.needed {
		return nil
	}
	if p.snapshotSHA256 == "" && p.stage != "" {
		if sum, _, err := sha256RegularDesktopFile(p.stage); err == nil {
			p.snapshotSHA256 = sum
		}
	}

	// 第一步：在移动任何文件之前盘点并哈希所有待隔离文件。
	p.planned = nil
	p.plannedPaths = nil
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		src := p.file + suffix
		info, statErr := os.Lstat(src)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return errors.New("数据库或附属文件类型异常")
		}
		sum, size, shaErr := sha256RegularDesktopFile(src)
		if shaErr != nil {
			return fmt.Errorf("校验待隔离数据库文件失败：%w", shaErr)
		}
		p.planned = append(p.planned, desktopRollbackFileDigest{
			Name:   filepath.Base(src),
			Size:   size,
			SHA256: sum,
		})
		p.plannedPaths = append(p.plannedPaths, src)
	}

	// 第二步：先原子落盘并 fsync 恢复事务清单，再允许执行任何 rename 操作。
	if err := triggerDesktopRecoveryFault("before_record_pending"); err != nil {
		return err
	}
	if err := p.persistPendingState(desktopRollbackPhaseIsolating); err != nil {
		return err
	}
	if err := triggerDesktopRecoveryFault("after_record_pending"); err != nil {
		return p.rollbackMoved(err)
	}

	// 第三步：逐个隔离 sidecar 与主库，任一步失败或崩溃时均有先落盘的清单守护。
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		src := p.file + suffix
		info, statErr := os.Lstat(src)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return p.rollbackMoved(errors.New("数据库或附属文件类型异常"))
		}
		stageTag := "primary"
		if suffix != "" {
			stageTag = suffix
		}
		if err := triggerDesktopRecoveryFault("before_move_" + stageTag); err != nil {
			return p.rollbackMoved(err)
		}
		if err := renameDesktopFileWithRetry(src, filepath.Join(p.dir, filepath.Base(src)), 25, 40*time.Millisecond); err != nil {
			return p.rollbackMoved(err)
		}
		p.moved = append(p.moved, src)
		if err := triggerDesktopRecoveryFault("after_move_" + stageTag); err != nil {
			return p.rollbackMoved(err)
		}
	}

	if err := p.persistPendingState(desktopRollbackPhaseIsolated); err != nil {
		return p.rollbackMoved(err)
	}

	// 第四步：将已验签快照原子落盘为活动主库，并立即持久化 db_restored 阶段。
	if err := triggerDesktopRecoveryFault("before_install_snapshot"); err != nil {
		return p.rollbackMoved(err)
	}
	if err := renameDesktopFileWithRetry(p.stage, p.file, 25, 40*time.Millisecond); err != nil {
		return p.rollbackMoved(err)
	}
	p.stage = ""
	if err := triggerDesktopRecoveryFault("after_install_snapshot"); err != nil {
		return p.undoApplied(err)
	}
	if err := p.persistPendingState(desktopRollbackPhaseDBRestored); err != nil {
		return p.undoApplied(err)
	}
	return nil
}

// 仅在候选进程已退出且持有桌面实例锁期间执行。兼容库保留已有写入，损坏或迁移后才隔离还原。
func restoreDesktopDatabase(data, backup string) error {
	plan, err := prepareDesktopDatabaseRestore(data, backup)
	if err != nil {
		return err
	}
	defer plan.cleanup()
	if err := plan.apply(); err != nil {
		return err
	}
	plan.finish()
	return nil
}

type discoveredPendingRollback struct {
	path      string
	isTop     bool
	backup    string
	quarantine string
}

// discoverPendingRollbacks 仅在可信数据目录的 desktop-updates 子树内发现未完成的恢复清单，
// 严格校验每层均为本地常规目录/文件（拒绝符号链接、目录联接与重解析点）。
func discoverPendingRollbacks(dataDir string) ([]discoveredPendingRollback, error) {
	if !regularLocalPath(dataDir, true) {
		return nil, errors.New("桌面数据目录属性异常")
	}
	updatesRoot := filepath.Join(dataDir, "desktop-updates")
	if _, err := os.Lstat(updatesRoot); os.IsNotExist(err) {
		return nil, nil
	}
	if !regularLocalPath(updatesRoot, true) {
		return nil, errors.New("桌面更新目录属性异常，疑似存在非法重解析点，已阻断启动")
	}

	var found []discoveredPendingRollback
	topPath := filepath.Join(updatesRoot, desktopRollbackPendingFileName)
	if _, err := os.Lstat(topPath); err == nil {
		if !regularLocalPath(topPath, false) {
			return nil, errors.New("检测到异常类型的恢复清单标记，已阻断启动，请人工核对 desktop-updates 目录")
		}
		found = append(found, discoveredPendingRollback{path: topPath, isTop: true})
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("检查恢复清单失败：%w", err)
	}

	entries, err := os.ReadDir(updatesRoot)
	if err != nil {
		return nil, fmt.Errorf("扫描桌面更新备份目录失败：%w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "backup-") || !isSafeSinglePathSegment(entry.Name()) {
			continue
		}
		backupPath := filepath.Join(updatesRoot, entry.Name())
		if !regularLocalPath(backupPath, true) {
			continue
		}
		subEntries, subErr := os.ReadDir(backupPath)
		if subErr != nil {
			continue
		}
		for _, sub := range subEntries {
			if !strings.HasPrefix(sub.Name(), "failed-database") || !isSafeSinglePathSegment(sub.Name()) {
				continue
			}
			qDir := filepath.Join(backupPath, sub.Name())
			if !regularLocalPath(qDir, true) {
				continue
			}
			qPending := filepath.Join(qDir, desktopRollbackPendingFileName)
			if _, statErr := os.Lstat(qPending); statErr == nil {
				if !regularLocalPath(qPending, false) {
					return nil, fmt.Errorf("隔离目录 %s 中存在异常恢复清单文件，已阻断启动", qDir)
				}
				found = append(found, discoveredPendingRollback{
					path:       qPending,
					isTop:      false,
					backup:     entry.Name(),
					quarantine: sub.Name(),
				})
			}
		}
	}
	return found, nil
}

// VerifyDesktopRecoveryGate 在原生桌面获取 desktop.lock 实例排他锁之后、打开数据库之前执行恢复门禁核验（#49）：
// - 无未完成回滚清单时直接放行；
// - 若检测到中断的回滚清单，严禁直接打开可能丢失 WAL 事务或与当前程序版本失配的数据库；
// - 仅当清单可验证、磁盘活动库摘要与干净旧快照 100% 一致、无残留 sidecar、且当前运行程序摘要严格匹配回滚旧版程序时，
//   才自动清理待恢复清单并放行（同时完整保留 failed-database 隔离现场与备份快照）；
// - 其余任何未完成或矛盾状态一律明确阻断启动并指明人工核对目录。
func VerifyDesktopRecoveryGate(dataDir, currentExe string) error {
	cleanData, err := filepath.Abs(strings.TrimSpace(dataDir))
	if err != nil {
		return fmt.Errorf("解析桌面数据目录失败：%w", err)
	}
	items, err := discoverPendingRollbacks(cleanData)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	updatesRoot := filepath.Join(cleanData, "desktop-updates")
	type loadedRecord struct {
		item   discoveredPendingRollback
		record desktopRollbackPendingRecord
	}
	var loaded []loadedRecord
	for _, it := range items {
		raw, readErr := os.ReadFile(it.path)
		if readErr != nil {
			return fmt.Errorf("检测到未完成的桌面回滚清单但无法读取（%s），为防损坏数据库已阻断启动：%w", it.path, readErr)
		}
		var rec desktopRollbackPendingRecord
		if jsonErr := json.Unmarshal(raw, &rec); jsonErr != nil {
			return fmt.Errorf("检测到损坏的桌面回滚清单（%s），为防打开失配数据库已阻断启动，请人工核对 %s", it.path, updatesRoot)
		}
		if rec.DBFileName == "" {
			rec.DBFileName = "nexus_v2.db"
		}
		if rec.DBFileName != "nexus_v2.db" {
			return fmt.Errorf("恢复清单目标库名异常（%q），已拒绝信任并阻断启动，请人工核对 %s", rec.DBFileName, updatesRoot)
		}
		if it.isTop {
			if !isSafeSinglePathSegment(rec.BackupName) || !isSafeSinglePathSegment(rec.QuarantineName) {
				return fmt.Errorf("恢复清单指向非法备份路径，已拒绝信任并阻断启动，请人工核对 %s", updatesRoot)
			}
		} else {
			if rec.BackupName != "" && rec.BackupName != it.backup {
				return fmt.Errorf("隔离目录恢复清单备份标识不一致，已阻断启动，请人工核对 %s", filepath.Join(updatesRoot, it.backup))
			}
			if rec.QuarantineName != "" && rec.QuarantineName != it.quarantine {
				return fmt.Errorf("隔离目录恢复清单目录标识不一致，已阻断启动，请人工核对 %s", filepath.Join(updatesRoot, it.backup))
			}
			rec.BackupName = it.backup
			rec.QuarantineName = it.quarantine
		}
		loaded = append(loaded, loadedRecord{item: it, record: rec})
	}

	// 确认所有发现的清单均属于同一次回滚事务（允许顶层标记与隔离目录清单成对存在）。
	refBackup := loaded[0].record.BackupName
	refQuarantine := loaded[0].record.QuarantineName
	for _, lr := range loaded[1:] {
		if lr.record.BackupName != refBackup || lr.record.QuarantineName != refQuarantine {
			return fmt.Errorf("检测到多份未完成的桌面更新回滚记录，为防数据撕裂已阻断启动，请人工核对 %s", updatesRoot)
		}
	}

	// 若同时存在顶层与隔离目录清单，优先以进度更靠前的权威记录校验，并要求两者阶段不冲突。
	authoritative := loaded[0].record
	for _, lr := range loaded[1:] {
		if lr.record.Phase == desktopRollbackPhaseFailed {
			authoritative = lr.record
			break
		}
		if lr.record.UpdatedAt > authoritative.UpdatedAt {
			authoritative = lr.record
		}
	}

	backupPath := filepath.Join(updatesRoot, refBackup)
	quarantinePath := filepath.Join(backupPath, refQuarantine)
	if !regularLocalPath(backupPath, true) || !regularLocalPath(quarantinePath, true) {
		return fmt.Errorf("未完成的桌面回滚对应备份或隔离目录不可访问或类型异常，已阻断启动，请人工核对 %s", updatesRoot)
	}

	// 核查是否可 100% 证明为“旧版程序 + 干净旧版快照”完整收尾态（仅缺清理清单）：
	// 1）若带程序替换（OldExeSHA256 非空），仅在阶段已推进至 exe_restored、或阶段为 db_restored 且目标程序与快照均 100% 确认已恢复为旧版时放行，
	//    并且绝不信任从备份目录 previous.exe 直接拉起——只有阶段进入 exe_restored 且当前运行程序摘要匹配旧版时才自动收尾；
	// 2）若为纯数据库恢复（OldExeSHA256 为空，如单独调用 restoreDesktopDatabase），则要求阶段为 db_restored。
	canFinalize := false
	if authoritative.SnapshotSHA256 != "" {
		if authoritative.OldExeSHA256 != "" {
			canFinalize = authoritative.Phase == desktopRollbackPhaseExeDone
		} else {
			canFinalize = authoritative.Phase == desktopRollbackPhaseDBRestored || authoritative.Phase == desktopRollbackPhaseExeDone
		}
	}
	if canFinalize {
		activeDB := filepath.Join(cleanData, "nexus_v2.db")
		snapshotDB := filepath.Join(backupPath, "nexus_v2.db")
		stageDB := filepath.Join(quarantinePath, "restore.db")
		if _, stErr := os.Lstat(stageDB); !os.IsNotExist(stErr) {
			canFinalize = false
		}
		// 恢复后的干净快照活动目录绝不应存在残留的 -wal/-shm/-journal 附属日志。
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, stErr := os.Lstat(activeDB + suffix); !os.IsNotExist(stErr) {
				canFinalize = false
				break
			}
		}
		if canFinalize {
			activeSHA, _, err1 := sha256RegularDesktopFile(activeDB)
			snapSHA, _, err2 := sha256RegularDesktopFile(snapshotDB)
			if err1 != nil || err2 != nil || activeSHA != authoritative.SnapshotSHA256 || snapSHA != authoritative.SnapshotSHA256 {
				canFinalize = false
			}
		}
		if canFinalize && authoritative.OldExeSHA256 != "" {
			if strings.TrimSpace(currentExe) == "" {
				canFinalize = false
			} else if exeSHA, _, exeErr := sha256RegularDesktopFile(currentExe); exeErr != nil || !strings.EqualFold(exeSHA, authoritative.OldExeSHA256) {
				canFinalize = false
			}
		}
	}

	if canFinalize {
		// 100% 验签通过：当前为完整一致的旧程序 + 干净旧快照，安全移除待恢复清单，保留备份与隔离现场。
		for _, lr := range loaded {
			if rmErr := os.Remove(lr.item.path); rmErr != nil && !os.IsNotExist(rmErr) {
				return fmt.Errorf("清理已完成的桌面回滚清单失败（%s）：%w", lr.item.path, rmErr)
			}
		}
		return nil
	}

	return fmt.Errorf("检测到上次桌面更新回滚尚未完成（阶段：%s），为防止打开失配或缺失 WAL 事务的数据库已阻断启动。原库隔离现场与备份快照保留在 %s，请人工核对后再启动", authoritative.Phase, backupPath)
}
