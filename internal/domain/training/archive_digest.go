package training

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

// 旧导出清单只有长度。提供了摘要时，在写入暂存文件的同时校验，避免再读一遍大模型。
func (s *Service) downloadArchiveFile(ctx context.Context, j Job, name string, meta map[string]any, dst io.Writer) error {
	path := remoteJobDir(j.ID) + "/out/" + name
	raw, present := meta["sha256"]
	if !present {
		return s.nodes.DownloadFromNode(ctx, j.NodeID, path, dst)
	}
	expected, _ := raw.(string)
	var want [sha256.Size]byte
	if len(expected) != hex.EncodedLen(len(want)) {
		return fmt.Errorf("%s 的 SHA-256 校验值格式有误", name)
	}
	if _, err := hex.Decode(want[:], []byte(expected)); err != nil {
		return fmt.Errorf("%s 的 SHA-256 校验值格式有误", name)
	}
	hash := sha256.New()
	if err := s.nodes.DownloadFromNode(ctx, j.NodeID, path, io.MultiWriter(dst, hash)); err != nil {
		return err
	}
	if !bytes.Equal(hash.Sum(nil), want[:]) {
		return fmt.Errorf("%s 的 SHA-256 校验失败，下载内容与导出文件不符", name)
	}
	return nil
}
