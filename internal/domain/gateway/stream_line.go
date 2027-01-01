package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	maxStreamLineBytes        = 8 << 20
	maxStreamLineFeedDuration = 2 * time.Minute
)

var errStreamLineTooLong = errors.New("上游单行事件超过 8 MiB 限制")

// sseEvent 表示按 WHATWG SSE 规范在一个事件边界组装完成的单个 data 事件载荷。
type sseEvent struct {
	payload    string // 按 "\n" 拼接后的完整 data 负载
	singleLine string // 若事件仅由单条 data: 行组成，保留原行以便零重编码直通
	multiLine  bool   // 是否由多条 data: 行合并而成
}

// sseEventAccumulator 遵循 WHATWG SSE §9.2.6 组装单事件内的多个连续 data: 行，
// 同时向后兼容缺失事件间空行但每行已是完整 JSON 或 [DONE] 的非标准上游实现。
type sseEventAccumulator struct {
	dataLines []string
	dataBytes int
	hasData   bool
	singleRaw string
}

// flush 结算当前已累积的 data 行并返回完整事件载荷。
func (a *sseEventAccumulator) flush() (sseEvent, bool) {
	if !a.hasData {
		return sseEvent{}, false
	}
	ev := sseEvent{
		payload:    strings.Join(a.dataLines, "\n"),
		singleLine: a.singleRaw,
		multiLine:  len(a.dataLines) > 1,
	}
	a.dataLines = a.dataLines[:0]
	a.dataBytes = 0
	a.hasData = false
	a.singleRaw = ""
	return ev, true
}

// isPendingCompleteJSON 判断当前已累积载荷是否已构成完整合法的顶层 JSON 对象，
// 用于在非标准上游漏发事件间空行且紧接下一条独立 JSON 事件时安全切分事件。
func (a *sseEventAccumulator) isPendingCompleteJSON() bool {
	if !a.hasData || len(a.dataLines) == 0 {
		return false
	}
	joined := strings.TrimSpace(strings.Join(a.dataLines, "\n"))
	if len(joined) < 2 || joined[0] != '{' || joined[len(joined)-1] != '}' {
		return false
	}
	return json.Valid([]byte(joined))
}

// feedLine 喂入去除行尾 CR/LF 后的单行 SSE 文本，返回本行触发交付的完整事件列表、
// 当前行是否为 data: 行、是否承载有效非空数据（用于看门狗喂狗）及超限错误。
func (a *sseEventAccumulator) feedLine(trimmed string) (events []sseEvent, isDataLine bool, meaningful bool, err error) {
	if trimmed == "" {
		if ev, ok := a.flush(); ok {
			return []sseEvent{ev}, false, false, nil
		}
		return nil, false, false, nil
	}
	if strings.HasPrefix(trimmed, "data:") {
		isDataLine = true
		val := trimmed[len("data:"):]
		// WHATWG SSE §9.2.6：字段名冒号后仅剥离至多一个 U+0020 空格。
		if strings.HasPrefix(val, " ") {
			val = val[1:]
		}
		cleanVal := strings.TrimSpace(val)
		meaningful = cleanVal != ""
		if cleanVal == "[DONE]" {
			if prev, ok := a.flush(); ok {
				events = append(events, prev)
			}
			events = append(events, sseEvent{
				payload:    "[DONE]",
				singleLine: trimmed,
				multiLine:  false,
			})
			return events, true, true, nil
		}
		if a.hasData && cleanVal != "" && a.isPendingCompleteJSON() {
			if prev, ok := a.flush(); ok {
				events = append(events, prev)
			}
		}
		added := len(val)
		if a.hasData {
			added++ // 拼接换行符 '\n'
		}
		if a.dataBytes+added > maxStreamLineBytes {
			return events, true, meaningful, errStreamLineTooLong
		}
		a.dataLines = append(a.dataLines, val)
		a.dataBytes += added
		if !a.hasData {
			a.singleRaw = trimmed
			a.hasData = true
		} else {
			a.singleRaw = ""
		}
		return events, true, meaningful, nil
	}
	return nil, false, false, nil
}

// flushEOF 在读取到 EOF 时结算尚未遇到空行的尾部数据事件。
func (a *sseEventAccumulator) flushEOF() (sseEvent, bool) {
	return a.flush()
}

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
