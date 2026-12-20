package training

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errIncompleteWeight = errors.New("训练结果归档不完整")

// removeArchiveBackupFn 删除修复归档替换后的旧备份目录，测试可注入失败模拟验证告警降级。
var removeArchiveBackupFn = os.RemoveAll

type weightDownload struct {
	file *os.File
	info os.FileInfo
	name string
}

func (s *Service) openWeightDownload(ctx context.Context, id string) (weightDownload, error) {
	job, err := s.Get(ctx, id)
	if err != nil {
		return weightDownload{}, err
	}
	if job.Status != StatusDone {
		return weightDownload{}, ErrNotFound
	}
	if s.voices == nil {
		return weightDownload{}, ErrNotFound
	}
	dir := s.voices.VoiceLoraDir(job.VoiceID)
	if dir == "" {
		return weightDownload{}, ErrNotFound
	}
	weight := specOf(job.Model).WeightFile
	// 严禁跟随符号链接且以非阻塞方式打开，防止命名管道阻塞与同目录软链逃逸；打开后按同一句柄校验类型与长度。
	f, info, err := openRegularReadOnlyNoFollow(filepath.Join(dir, weight))
	if errors.Is(err, os.ErrNotExist) {
		return weightDownload{}, ErrNotFound
	}
	if errors.Is(err, errNotRegularFile) {
		return weightDownload{}, fmt.Errorf("%w：权重不是有效的非空文件", errIncompleteWeight)
	}
	if err != nil {
		return weightDownload{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		f.Close()
		return weightDownload{}, fmt.Errorf("%w：权重不是有效的非空文件", errIncompleteWeight)
	}
	// 旧任务可能没有长度；已登记的字节数只对应权重，不包括同目录的配置或试听。
	if job.LoraBytes > 0 && info.Size() != job.LoraBytes {
		f.Close()
		return weightDownload{}, fmt.Errorf("%w：权重有 %d 字节，记录为 %d 字节", errIncompleteWeight, info.Size(), job.LoraBytes)
	}
	return weightDownload{file: f, info: info, name: job.Name + "-" + job.Model + "-" + weight}, nil
}

// registeredArchive 在接触已有的本地权重或显卡缓存前核对归属。
// 首版只有 VoxCPM2，登记备注以「训练任务」开头；多模型版另有模型标签。
func (s *Service) registeredArchive(ctx context.Context, j Job, spec ModelSpec) (bool, error) {
	var id, name, kind, model, note string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, name, kind, train_model, note FROM voice_profiles
		WHERE id = ? OR name_key = ?`, j.VoiceID, strings.ToLower(j.Name)).Scan(&id, &name, &kind, &model, &note)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	source := "训练任务 " + j.ID
	matchesSource := note == spec.Label+" "+source || (spec.ID == "voxcpm2" && note == source)
	if id != j.VoiceID || name != j.Name || kind != "lora" || model != spec.ID || !matchesSource {
		return false, errors.New("音色编号或名称已被其他音色占用")
	}
	return true, nil
}

// publishArchive 只返回本次新建目录的身份，登记失败时用它判断哪些文件可清理。
func publishArchive(stage, target string, registered bool) (os.FileInfo, error) {
	_, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		f, err := os.Open(stage)
		if err != nil {
			return nil, err
		}
		// Windows 的路径 Stat 会在 SameFile 时重开旧路径，须在改名前从句柄取得身份。
		info, err := f.Stat()
		err = errors.Join(err, f.Close())
		if err != nil {
			return nil, err
		}
		return info, os.Rename(stage, target)
	}
	if err != nil {
		return nil, err
	}
	if !registered {
		// 老版本可能已保存文件但还没登记。仅在文件完全一致时复用，保留原目录。
		files, err := os.ReadDir(stage)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			left, err := archiveFileHash(filepath.Join(stage, f.Name()))
			if err != nil {
				return nil, err
			}
			right, err := archiveFileHash(filepath.Join(target, f.Name()))
			if err != nil || left != right {
				return nil, fmt.Errorf("音色目录已有不同的文件，已保留原文件 %s", f.Name())
			}
		}
		return nil, nil
	}
	// 已确认是同一训练的损坏归档。若替换失败，可用旧目录恢复。
	backup := stage + "-previous"
	if err := os.Rename(target, backup); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, target); err != nil {
		return nil, errors.Join(err, os.Rename(backup, target))
	}
	if rmErr := removeArchiveBackupFn(backup); rmErr != nil {
		// 新权重目录已原子切换生效，删旧备份失败仅记告警并留待启动孤儿清理回收，避免误标任务失败。
		slog.Warn("归档已原子切换成功，清理旧备份目录失败将留待孤儿清理回收", "backup", backup, "error", rmErr)
	}
	return nil, nil
}

func archiveFileHash(path string) ([32]byte, error) {
	var sum [32]byte
	f, _, err := openRegularReadOnlyNoFollow(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	copy(sum[:], h.Sum(nil))
	return sum, err
}

func (s *Service) discardUnregisteredArchive(ctx context.Context, job Job, dir string, created os.FileInfo) error {
	// 停机或上游登记超时取消时仍须以独立短超时完成引用核对与孤儿目录清理，防止泄露 4~8 GiB 权重并阻断续传。
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var refs int
	err := s.store.Reader().QueryRowContext(cleanCtx, `SELECT (SELECT COUNT(*) FROM voice_profiles WHERE id = ?) +
		(SELECT COUNT(*) FROM training_jobs WHERE voice_id = ? AND id <> ?)`, job.VoiceID, job.VoiceID, job.ID).Scan(&refs)
	if err != nil || refs != 0 {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil || !os.SameFile(created, info) {
		return err
	}
	return os.RemoveAll(dir)
}

// localArchiveSize 读取模型实际需要的两份文件。返回零表示需要从显卡重新下载。
func localArchiveSize(dir string, spec ModelSpec, expected int64) (int64, error) {
	if dir == "" {
		return 0, errors.New("服务器未配置音色存放目录")
	}
	var bytes int64
	for _, file := range []string{spec.WeightFile, spec.ConfigFile} {
		info, err := os.Lstat(filepath.Join(dir, file))
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return 0, nil
		}
		if file == spec.WeightFile {
			bytes = info.Size()
		}
	}
	if expected > 0 && bytes != expected {
		return 0, nil
	}
	return bytes, nil
}
