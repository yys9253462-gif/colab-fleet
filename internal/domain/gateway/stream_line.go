package gateway

import (
	"bufio"
	"errors"
	"strings"
)

var errStreamLineTooLong = errors.New("上游单行事件超过 8 MiB 限制")

func readStreamLine(r *bufio.Reader) (string, error) {
	var line strings.Builder
	for {
		piece, err := r.ReadSlice('\n')
		if line.Len()+len(piece) > 8<<20 {
			return "", errStreamLineTooLong
		}
		line.Write(piece)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line.String(), err
		}
	}
}
