package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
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

// desktopDatabaseRestorePlan 封装两阶段数据库恢复预备结果，确保先验证快照并准备好恢复文件，再执行替换。
type desktopDatabaseRestorePlan struct {
	needed  bool
	file    string
	dir     string
	stage   string
	moved   []string
	pending string
}

// 进程若在两次替换之间中断，隔离目录里的清单记录原库及配套日志的精确集合。
// 清单仅用于核对恢复现场，不会把磁盘中的路径直接作为重命名指令执行。
func (p *desktopDatabaseRestorePlan) recordPending() error {
	f, err := os.OpenFile(filepath.Join(p.dir, "rollback-pending.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	p.pending = f.Name()
	record := struct {
		Phase    string
		Original []string
	}{"原库已隔离，快照与程序替换待确认", p.moved}
	err = json.NewEncoder(f).Encode(record)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (p *desktopDatabaseRestorePlan) finish() {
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
	// 逆序恢复，先放回原主库，再恢复与其匹配的日志。程序仍为新版时不能给旧快照配上新版日志。
	for _, name := range slices.Backward(p.moved) {
		if e := renameDesktopFileWithRetry(filepath.Join(p.dir, filepath.Base(name)), name, 25, 40*time.Millisecond); e != nil {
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
	stage := filepath.Join(p.dir, "restore.db")
	if err := renameDesktopFileWithRetry(p.file, stage, 25, 40*time.Millisecond); err != nil {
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
			return &desktopDatabaseRestorePlan{needed: false, file: file}, nil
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
	if versions, verifyErr := desktopSchema(ctx, stage); verifyErr != nil || !slices.Equal(versions, old) {
		_ = os.Remove(stage)
		_ = os.Remove(dir)
		return nil, errors.New("恢复文件校验未通过")
	}
	return &desktopDatabaseRestorePlan{
		needed: true,
		file:   file,
		dir:    dir,
		stage:  stage,
	}, nil
}

// apply 将当前损坏或已变更的数据库及其 -wal/-shm/-journal 完整隔离到独立目录，再将已验签的干净快照落盘。
func (p *desktopDatabaseRestorePlan) apply() error {
	if p == nil || !p.needed {
		return nil
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		src := p.file + suffix
		info, statErr := os.Lstat(src)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return p.rollbackMoved(errors.New("数据库或附属文件类型异常"))
		}
		if err := renameDesktopFileWithRetry(src, filepath.Join(p.dir, filepath.Base(src)), 25, 40*time.Millisecond); err != nil {
			return p.rollbackMoved(err)
		}
		p.moved = append(p.moved, src)
	}
	if err := p.recordPending(); err != nil {
		return p.rollbackMoved(err)
	}
	if err := renameDesktopFileWithRetry(p.stage, p.file, 25, 40*time.Millisecond); err != nil {
		return p.rollbackMoved(err)
	}
	p.stage = ""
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
