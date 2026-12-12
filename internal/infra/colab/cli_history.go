package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"
)

const historyBlockSize = 32 << 10

// SessionCreatedAt 只采用当前实例清单中同名且同端点的最近一次创建事件。
func (p *CLIProfile) SessionCreatedAt(ctx context.Context, name, endpoint string) (time.Time, bool) {
	if !cliName.MatchString(name) || endpoint == "" {
		return time.Time{}, false
	}
	f, err := os.Open(filepath.Join(p.home, ".config", "colab-cli", "history", name+".jsonl"))
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return time.Time{}, false
	}
	return latestCLIHistoryStart(ctx, f, info.Size(), endpoint)
}

// 官方 CLI 按名字追加 JSONL，普通执行输出可能很长。从末尾分块查找，
// 找到最近的生命周期边界就停止；长期运行的会话也可以一直追溯到文件开头。
func latestCLIHistoryStart(ctx context.Context, r io.ReaderAt, size int64, endpoint string) (time.Time, bool) {
	block := make([]byte, historyBlockSize)
	lineEnd := size
	for pos := size; pos > 0; {
		if ctx.Err() != nil {
			return time.Time{}, false
		}
		start := max(int64(0), pos-historyBlockSize)
		page := block[:pos-start]
		if _, err := r.ReadAt(page, start); err != nil {
			return time.Time{}, false
		}
		remaining := page
		for {
			newline := bytes.LastIndexByte(remaining, '\n')
			if newline < 0 && start != 0 {
				break
			}
			lineStart := start + int64(newline+1)
			length := lineEnd - lineStart
			if length > 0 {
				const maxRecord = 64 << 10
				want := length
				if length > maxRecord {
					want = 4096
				} // 不复制大段执行输出，只辨认官方事件头。
				var data []byte
				if lineStart+want <= pos {
					data = page[lineStart-start : lineStart-start+want]
				} else {
					data = make([]byte, want)
					if _, err := r.ReadAt(data, lineStart); err != nil {
						return time.Time{}, false
					}
				}
				if length > maxRecord {
					if !ordinaryCLIHistoryPrefix(data) {
						return time.Time{}, false
					}
				} else if created, boundary := cliHistoryBoundary(data, endpoint); boundary {
					return created, !created.IsZero()
				}
			}
			if newline < 0 {
				break
			}
			lineEnd = lineStart - 1
			remaining = remaining[:newline]
		}
		pos = start
	}
	return time.Time{}, false
}

func cliHistoryBoundary(data []byte, endpoint string) (time.Time, bool) {
	var event struct {
		Kind      string          `json:"event_type"`
		Endpoint  json.RawMessage `json:"endpoint"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if json.Unmarshal(data, &event) != nil {
		return time.Time{}, false
	}
	switch event.Kind {
	case "session_created":
		var found, stamp string
		if json.Unmarshal(event.Endpoint, &found) == nil && found == endpoint && json.Unmarshal(event.Timestamp, &stamp) == nil {
			if created, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				return created.UTC(), true
			}
		}
		return time.Time{}, true
	case "session_terminated":
		return time.Time{}, true
	}
	return time.Time{}, false
}

// v0.8.1 先写 timestamp、event_type，再写事件数据。头部无法辨认时不能越过它采用旧实例。
func ordinaryCLIHistoryPrefix(prefix []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return true
	} // 损坏或不是事件对象。
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			break
		}
		if key == "event_type" {
			var kind string
			return dec.Decode(&kind) == nil && kind != "" && kind != "session_created" && kind != "session_terminated"
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			break
		}
	}
	return false
}
