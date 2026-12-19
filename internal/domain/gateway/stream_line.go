package gateway

import (
	"bufio"
	"errors"
	"strings"
	"time"
)

const (
	maxStreamLineBytes        = 8 << 20
	maxStreamLineFeedDuration = 2 * time.Minute
)

var errStreamLineTooLong = errors.New("上游单行事件超过 8 MiB 限制")

func readStreamLine(r *bufio.Reader) (string, error) {
	return readStreamLineWithProgress(r, nil)
}

// readStreamLineWithProgress 逐片读取单行流式事件，遇超长分片（bufio.ErrBufferFull）且读到有效字节时调用 onProgress 喂狗，
// 同时施加单行喂狗总时长上限，防止慢速滴漏永久占住连接。
func readStreamLineWithProgress(r *bufio.Reader, onProgress func()) (string, error) {
	var line strings.Builder
	started := time.Now()
	for {
		piece, err := r.ReadSlice('\n')
		if line.Len()+len(piece) > maxStreamLineBytes {
			return "", errStreamLineTooLong
		}
		if len(piece) > 0 {
			line.Write(piece)
			if onProgress != nil && errors.Is(err, bufio.ErrBufferFull) && time.Since(started) <= maxStreamLineFeedDuration {
				onProgress()
			}
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line.String(), err
		}
	}
}
