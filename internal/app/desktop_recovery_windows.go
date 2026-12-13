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

// 仅在候选进程已退出且持有桌面实例锁期间执行。相同迁移版本保留已有写入。
// 迁移发生时将新版的数据库与配套日志完整保留在独立目录，不删除用户数据。
func restoreDesktopDatabase(data, backup string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	file := filepath.Join(data, "nexus_v2.db")
	snapshot := filepath.Join(backup, "nexus_v2.db")
	old, err := desktopSchema(ctx, snapshot)
	if err != nil {
		return fmt.Errorf("数据库快照无效：%w", err)
	}
	current, err := desktopSchema(ctx, file)
	if err != nil {
		return fmt.Errorf("无法确认当前数据库版本：%w", err)
	}
	if slices.Equal(current, old) {
		return nil
	}
	if !slices.Equal(old, current[:min(len(current), len(old))]) {
		return errors.New("数据库迁移记录与升级前快照无关，拒绝覆盖")
	}
	dir := filepath.Join(backup, "failed-database")
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	stage := filepath.Join(dir, "restore.db")
	if err = copyDesktopFile(snapshot, stage); err != nil {
		return err
	}
	defer os.Remove(stage)
	if versions, verifyErr := desktopSchema(ctx, stage); verifyErr != nil || !slices.Equal(versions, old) {
		return errors.New("恢复文件校验未通过")
	}
	var moved []string
	restoreMoved := func(cause error) error {
		for _, name := range moved {
			if e := os.Rename(filepath.Join(dir, filepath.Base(name)), name); e != nil {
				cause = errors.Join(cause, e)
			}
		}
		return cause
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		src := file + suffix
		info, statErr := os.Lstat(src)
		if suffix != "" && os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || !info.Mode().IsRegular() {
			return restoreMoved(errors.New("数据库或附属文件类型异常"))
		}
		if err = os.Rename(src, filepath.Join(dir, filepath.Base(src))); err != nil {
			return restoreMoved(err)
		}
		moved = append(moved, src)
	}
	if err = os.Rename(stage, file); err != nil {
		return restoreMoved(err)
	}
	return nil
}
