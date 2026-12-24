package app

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const desktopBackupKeep = 5
const desktopDiskReserve uint64 = 128 << 20
const desktopSuccessMarker = ".update-succeeded"

func desktopAvailableBytes(dir string) (uint64, error) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var available uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &available, nil, nil); err != nil {
		return 0, err
	}
	return available, nil
}

func checkDesktopDiskSpace(dir string, need uint64, free func(string) (uint64, error)) error {
	available, err := free(dir)
	if err != nil {
		return errors.New("无法核对桌面更新磁盘剩余空间，已取消更新")
	}
	if available < need {
		return fmt.Errorf("桌面更新空间不足（可用 %d MiB，需要至少 %d MiB），请释放磁盘空间后重试", available>>20, (need+(1<<20)-1)>>20)
	}
	return nil
}

func desktopFileSize(path string, optional bool) (uint64, error) {
	info, err := os.Lstat(path)
	if optional && os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return 0, errors.New("磁盘预检发现异常文件")
	}
	return uint64(info.Size()), nil
}

func checkDesktopBackupSpace(data, target string) error {
	old, err := desktopFileSize(target, false)
	if err != nil {
		return err
	}
	// Reserve room for the snapshot, SQLite's temporary files and a failed DB
	// retained alongside the recovered database. Count WAL/SHM as conservative overhead.
	var dbBytes uint64
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		n, e := desktopFileSize(filepath.Join(data, "nexus_v2.db")+suffix, suffix != "")
		if e != nil {
			return e
		}
		if n > (^uint64(0) - dbBytes) {
			return errors.New("数据库大小超出安全计算范围")
		}
		dbBytes += n
	}
	// Include rollback executable staging in the data-volume estimate; this also
	// covers shared executable/data volumes without relying on drive-letter aliases.
	if old > (^uint64(0)-desktopDiskReserve)/2 || dbBytes > (^uint64(0)-desktopDiskReserve-2*old)/3 {
		return errors.New("桌面备份大小超出安全计算范围")
	}
	if err := checkDesktopDiskSpace(filepath.Dir(target), old+desktopDiskReserve, desktopAvailableBytes); err != nil {
		return err
	}
	return checkDesktopDiskSpace(data, 2*old+3*dbBytes+desktopDiskReserve, desktopAvailableBytes)
}

func regularLocalPath(path string, wantDir bool) bool {
	info, err := os.Lstat(path)
	if err != nil || (wantDir && !info.IsDir()) || (!wantDir && !info.Mode().IsRegular()) {
		return false
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(ptr)
	return err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// Only a confirmed healthy update receives a success marker. Legacy,
// interrupted and failed-database backups are deliberately left for review.
func markDesktopBackupSuccess(backup, tag string) error {
	if !regularLocalPath(backup, true) {
		return errors.New("桌面更新备份目录属性异常")
	}
	marker, err := os.OpenFile(filepath.Join(backup, desktopSuccessMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(marker, tag); err == nil {
		err = marker.Sync()
	}
	return errors.Join(err, marker.Close())
}

type desktopSuccessfulBackup struct {
	path      string
	completed time.Time
}

func listDesktopSuccessfulBackup(root string) ([]desktopSuccessfulBackup, error) {
	if !regularLocalPath(root, true) {
		return nil, errors.New("桌面更新目录属性异常")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var backups []desktopSuccessfulBackup
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "backup-") {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if !regularLocalPath(path, true) {
			continue
		}
		contents, e := os.ReadDir(path)
		if e != nil || len(contents) != 3 {
			continue
		}
		names := map[string]bool{"previous.exe": true, "nexus_v2.db": true, desktopSuccessMarker: true}
		valid := true
		for _, item := range contents {
			if !names[item.Name()] || !regularLocalPath(filepath.Join(path, item.Name()), false) {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		marker, e := os.Stat(filepath.Join(path, desktopSuccessMarker))
		if e != nil {
			continue
		}
		backups = append(backups, desktopSuccessfulBackup{path, marker.ModTime()})
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].completed.Equal(backups[j].completed) {
			return backups[i].path > backups[j].path
		}
		return backups[i].completed.After(backups[j].completed)
	})
	return backups, nil
}

func pruneDesktopSuccessfulBackups(root, current string, keep int) error {
	backups, err := listDesktopSuccessfulBackup(root)
	if err != nil {
		return err
	}
	if keep < 1 {
		keep = 1
	}
	kept := 0
	// The current helper is executing in current, so never touch those files.
	for _, item := range backups {
		if strings.EqualFold(filepath.Clean(item.path), filepath.Clean(current)) {
			kept++
			break
		}
	}
	for _, item := range backups {
		if strings.EqualFold(filepath.Clean(item.path), filepath.Clean(current)) {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		// Revalidate the directory and exactly the known three regular files;
		// no recursive traversal, no deletion through junctions or symlinks.
		if !regularLocalPath(root, true) || !regularLocalPath(item.path, true) {
			continue
		}
		contents, e := os.ReadDir(item.path)
		if e != nil || len(contents) != 3 {
			continue
		}
		valid := true
		for _, name := range []string{"previous.exe", "nexus_v2.db", desktopSuccessMarker} {
			if !regularLocalPath(filepath.Join(item.path, name), false) {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		for _, name := range []string{"previous.exe", "nexus_v2.db", desktopSuccessMarker} {
			if e = os.Remove(filepath.Join(item.path, name)); e != nil {
				log.Printf("桌面历史升级备份清理未完成：%v", e)
				valid = false
				break
			}
		}
		if valid {
			_ = os.Remove(item.path)
		}
	}
	return nil
}

func finalizeDesktopBackup(helper, tag string) {
	backup := filepath.Dir(helper)
	if err := markDesktopBackupSuccess(backup, tag); err != nil {
		log.Printf("桌面升级成功，备份保留标记写入失败：%v", err)
		return
	}
	if err := pruneDesktopSuccessfulBackups(filepath.Dir(backup), backup, desktopBackupKeep); err != nil {
		log.Printf("桌面升级成功，历史备份清理失败：%v", err)
	}
}
