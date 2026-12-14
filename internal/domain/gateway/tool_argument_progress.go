// 包 gateway 的流式工具参数 JSON 对象完成度追踪器（O(1) 常数空间，无缓冲上限）。
package gateway

// toolArgumentState 以 O(1) 常数空间追踪单个工具调用的参数增量流是否已构成完整的顶层 JSON 对象，
// 不缓存整段参数文本，彻底避免大文件写入等场景触发缓冲上限。
type toolArgumentState struct {
	started    bool // 是否已见到顶层对象起始符 '{'
	closed     bool // 顶层对象是否已正常闭合（嵌套深度回到 0）
	invalid    bool // 是否出现非法前缀或闭合后存在多余非空白尾随字符
	inString   bool // 当前扫描点是否处于 JSON 字符串字面量内
	escaped    bool // 字符串内前一字节是否为反斜杠转义符
	depth      int  // 当前花括号嵌套层级
	hasContent bool // 是否收到过至少一个非空白字节
}

func (s *toolArgumentState) add(delta string) {
	if s.invalid || delta == "" {
		return
	}
	for i := 0; i < len(delta); i++ {
		c := delta[i]
		isSpace := c == ' ' || c == '\t' || c == '\r' || c == '\n'
		if !s.started {
			if isSpace {
				continue
			}
			s.hasContent = true
			if c == '{' {
				s.started = true
				s.depth = 1
				continue
			}
			s.invalid = true
			return
		}
		if s.closed {
			if isSpace {
				continue
			}
			s.invalid = true
			s.closed = false
			return
		}
		if !isSpace {
			s.hasContent = true
		}
		if s.inString {
			if s.escaped {
				s.escaped = false
				continue
			}
			if c == '\\' {
				s.escaped = true
			} else if c == '"' {
				s.inString = false
			}
			continue
		}
		switch c {
		case '"':
			s.inString = true
		case '{':
			s.depth++
		case '}':
			s.depth--
			if s.depth == 0 {
				s.closed = true
			} else if s.depth < 0 {
				s.invalid = true
				return
			}
		}
	}
}

func (s *toolArgumentState) complete() bool {
	return s.started && s.closed && !s.invalid && !s.inString && s.depth == 0
}

// toolArgumentProgress 按槽位管理多个并发工具调用的参数完成度状态。
type toolArgumentProgress struct {
	states map[int]*toolArgumentState
}

func (p *toolArgumentProgress) add(index int, delta string) {
	if delta == "" {
		return
	}
	if p.states == nil {
		p.states = make(map[int]*toolArgumentState)
	}
	st := p.states[index]
	if st == nil {
		st = &toolArgumentState{}
		p.states[index] = st
	}
	st.add(delta)
}

func (p *toolArgumentProgress) complete(order []int) bool {
	if len(order) == 0 || len(p.states) == 0 {
		return false
	}
	for _, idx := range order {
		st := p.states[idx]
		if st == nil || !st.complete() {
			return false
		}
	}
	return true
}
