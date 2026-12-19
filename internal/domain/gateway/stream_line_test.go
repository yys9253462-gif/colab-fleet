package gateway

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestStreamLineNormalAndEOFWithoutNewline(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader("data: first\n\ndata: tail-no-nl"), 16)

	line1, err := readStreamLine(r)
	if err != nil || line1 != "data: first\n" {
		t.Fatalf("第一行读取异常: line=%q err=%v", line1, err)
	}
	line2, err := readStreamLine(r)
	if err != nil || line2 != "\n" {
		t.Fatalf("空行读取异常: line=%q err=%v", line2, err)
	}
	line3, err := readStreamLine(r)
	if !errors.Is(err, io.EOF) || line3 != "data: tail-no-nl" {
		t.Fatalf("无尾随换行遇 EOF 读取异常: line=%q err=%v", line3, err)
	}
}

func TestStreamLineMultiSliceAcrossSmallBufferAnd8MiBBoundary(t *testing.T) {
	// 跨 bufio.ErrBufferFull 多分片拼接：缓冲仅 32 字节，行长 4096 字节
	payload := "data: " + strings.Repeat("x", 4090) + "\n"
	r := bufio.NewReaderSize(strings.NewReader(payload), 32)
	got, err := readStreamLine(r)
	if err != nil || got != payload {
		t.Fatalf("跨小缓冲多分片读取失败: len=%d want=%d err=%v", len(got), len(payload), err)
	}

	// 恰好 8 MiB（含末尾换行）应放行
	const maxLen = 8 << 20
	exact := strings.Repeat("a", maxLen-1) + "\n"
	gotExact, err := readStreamLine(bufio.NewReaderSize(strings.NewReader(exact), 4096))
	if err != nil || len(gotExact) != maxLen {
		t.Fatalf("恰好 8 MiB 应放行: len=%d err=%v", len(gotExact), err)
	}

	// 8 MiB + 1 字节必须返回 errStreamLineTooLong
	over := strings.Repeat("a", maxLen) + "\n"
	_, err = readStreamLine(bufio.NewReaderSize(strings.NewReader(over), 4096))
	if !errors.Is(err, errStreamLineTooLong) {
		t.Fatalf("超过 8 MiB 必须报 errStreamLineTooLong，实际 %v", err)
	}
}

func TestStreamLineWithProgressResetsWatchdogOnLongLine(t *testing.T) {
	// 构造 96 KiB 长单行并用 4 KiB 缓冲读取，验证跨多段 ErrBufferFull 持续回调 onProgress 喂狗且内容零损坏。
	payload := "data: " + strings.Repeat("长单行数据", 6500) + "\n"
	r := bufio.NewReaderSize(strings.NewReader(payload), 4096)
	progressHits := 0
	got, err := readStreamLineWithProgress(r, func() {
		progressHits++
	})
	if err != nil {
		t.Fatalf("长单行读取失败: %v", err)
	}
	if got != payload {
		t.Fatalf("长单行内容损坏: gotLen=%d wantLen=%d", len(got), len(payload))
	}
	if progressHits < 10 {
		t.Fatalf("长单行分段读取期间应持续触发 onProgress 喂狗回调，实际仅触发 %d 次", progressHits)
	}
}
