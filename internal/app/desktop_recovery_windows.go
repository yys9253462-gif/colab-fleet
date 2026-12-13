package app

import (
	"context"
	"errors"
	"fmt"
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

// desktopDatabaseHasDirtyJournal 检查数据库是否存在非空预写日志或回滚日志。
// 新版崩溃或被强杀后往往残留未刷盘的 -wal/-journal，此时绝不能将当前库视作干净未改动状态保留。
func desktopDatabaseHasDirtyJournal(file string) (bool, error) {
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Lstat(file + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, errors.New("数据库或附属文件类型异常")
		}
		if info.Size() > 0 {
			return true, nil
		}
	}
	return false, nil
}

// desktopDatabaseRestorePlan 封装两阶段数据库恢复预备结果，确保先验证快照并准备好恢复文件，再执行替换。
type desktopDatabaseRestorePlan struct {
	needed bool
	file   string
	dir    string
	stage  string
	moved  []string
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
	for _, name := range p.moved {
		if e := renameDesktopFileWithRetry(filepath.Join(p.dir, filepath.Base(name)), name, 25, 40*time.Millisecond); e != nil {
			cause = errors.Join(cause, e)
		}
	}
	return cause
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
	fileExists := false
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, statErr := os.Lstat(file + suffix)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, errors.New("数据库或附属文件类型异常")
		}
		if suffix == "" {
			fileExists = true
		}
	}
	if fileExists {
		dirtyJournal, journalErr := desktopDatabaseHasDirtyJournal(file)
		if journalErr != nil {
			return nil, journalErr
		}
		// 仅在无未刷盘日志、当前库完整可读且迁移版本与快照完全一致时，才保留当前库写入。
		// 若当前库损坏、残缺、只读检查失败、残留未刷盘 WAL 或版本变化，一律隔离现场并用干净快照还原。
		if !dirtyJournal {
			if current, curErr := desktopSchema(ctx, file); curErr == nil && slices.Equal(current, old) {
				return &desktopDatabaseRestorePlan{needed: false, file: file}, nil
			}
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
		return nil, err
	}
	if versions, verifyErr := desktopSchema(ctx, stage); verifyErr != nil || !slices.Equal(versions, old) {
		_ = os.Remove(stage)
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
	if err := renameDesktopFileWithRetry(p.stage, p.file, 25, 40*time.Millisecond); err != nil {
		return p.rollbackMoved(err)
	}
	p.stage = ""
	return nil
}

// 仅在候选进程已退出且持有桌面实例锁期间执行。相同迁移版本且无损坏/未刷盘日志时保留已有写入。
// 发生迁移、损坏或残留未刷盘 WAL 时，先校验快照完好，再将当前数据库与配套日志隔离保留在独立目录并用快照还原。
func restoreDesktopDatabase(data, backup string) error {
	plan, err := prepareDesktopDatabaseRestore(data, backup)
	if err != nil {
		return err
	}
	defer plan.cleanup()
	return plan.apply()
}
