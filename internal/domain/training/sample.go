package training

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxSampleBytes = 8 << 20

func (s *Service) hasSavedSample(j Job) bool {
	if j.samplePublished != nil && !*j.samplePublished {
		return false
	}
	info, err := os.Lstat(filepath.Join(s.jobDir(j.ID), "sample.wav"))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxSampleBytes
}

func (s *Service) publishTrainingSample(ctx context.Context, j Job, out map[string]any) ([]byte, error) {
	if reason, _ := out["sample_error"].(string); reason != "" {
		return nil, errors.New("本次试听生成失败")
	}
	files, _ := out["files"].(map[string]any)
	meta, _ := files["sample.wav"].(map[string]any)
	size, _ := meta["size"].(float64)
	if size <= 0 || size > maxSampleBytes || float64(int64(size)) != size {
		return nil, errors.New("本次导出没有可用的试听")
	}
	dir := s.jobDir(j.ID)
	if err := s.checkDiskSpace(s.dataDir, uint64(int64(size))); err != nil {
		return nil, errors.New("本次试听未保存：" + err.Error())
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errors.New("本次试听未保存：无法创建任务目录")
	}
	tmp, err := os.CreateTemp(dir, ".sample-*.part")
	if err != nil {
		return nil, errors.New("本次试听未保存：无法创建临时文件")
	}
	defer os.Remove(tmp.Name())
	dctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	target := struct {
		io.Writer
		io.Closer
	}{&limitedWriter{w: tmp, n: int64(size)}, tmp}
	downloadErr := s.nodes.DownloadFromNode(dctx, j.NodeID, remoteJobDir(j.ID)+"/out/sample.wav", target)
	closeErr := tmp.Close()
	if downloadErr != nil {
		return nil, errors.New("本次试听未保存：下载未完成")
	}
	if closeErr != nil {
		return nil, errors.New("本次试听未保存：临时文件未能写完")
	}
	data, err := os.ReadFile(tmp.Name())
	if err != nil || len(data) == 0 || float64(len(data)) != size {
		return nil, errors.New("本次试听未保存：下载文件不完整或无法读取")
	}
	if expected, exists := meta["sha256"]; exists {
		hash, _ := expected.(string)
		digest := sha256.Sum256(data)
		if !strings.EqualFold(hash, hex.EncodeToString(digest[:])) {
			return nil, errors.New("本次试听未保存：下载内容与导出文件的校验值不符")
		}
	}
	if _, leased := leaseFrom(ctx); leased {
		if err := s.renewLease(ctx, j.ID, StatusSaving); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, "sample.wav")); err != nil {
		return nil, errors.New("本次试听未保存：无法替换任务的试听文件")
	}
	return data, nil
}
