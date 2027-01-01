// 包 gateway 的流式工具参数严格 JSON 对象完成度追踪器（有界栈 O(深度) 空间，零参数文本缓存）。
package gateway

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	maxToolArgJSONDepth      = 1024
	maxTrackedTopLevelKeys   = 256
	maxTrackedTopLevelKeyLen = 256
)

type jsonExpectKind uint8

const (
	jsonExpectObjOpen jsonExpectKind = iota
	jsonExpectKeyOrObjClose
	jsonExpectKey
	jsonExpectColon
	jsonExpectValue
	jsonExpectValueOrArrClose
	jsonExpectCommaOrClose
	jsonExpectEOF
)

type jsonTokenKind uint8

const (
	jsonTokNone jsonTokenKind = iota
	jsonTokString
	jsonTokNumber
	jsonTokLiteral
)

type jsonNumStage uint8

const (
	jsonNumAfterMinus jsonNumStage = iota
	jsonNumLeadingZero
	jsonNumIntDigits
	jsonNumAfterDot
	jsonNumFracDigits
	jsonNumAfterExp
	jsonNumAfterExpSign
	jsonNumExpDigits
)

// toolArgumentState 以严格 RFC 8259 增量下推状态机校验单个工具调用的参数流是否构成完整且合法的顶层 JSON 对象。
// 不缓存整段参数文本，嵌套深度 <= 32 时零堆分配，彻底杜绝大文件参数内存膨胀，并拦截缺值/尾逗号/未闭数组等非法 JSON。
type toolArgumentState struct {
	started    bool // 是否已见到顶层对象起始符 '{'
	closed     bool // 顶层对象是否已严格合法闭合
	invalid    bool // 是否出现任何不符合 RFC 8259 语法的非法字节或结构
	hasContent bool // 是否收到过至少一个非空白字节

	expect jsonExpectKind
	tok    jsonTokenKind

	// 字符串状态
	strForKey bool
	escaped   bool
	unicodeN  uint8 // >0 表示正在读取 \uXXXX 的剩余十六进制字节数（1..4）

	// 数字状态
	numStage jsonNumStage

	// 字面量状态（true / false / null）
	litTarget string
	litPos    uint8

	// 容器嵌套栈：'{' 或 '['，浅层使用内联定长数组实现 0 堆分配，超 32 层自动溢至有界切片（上限 1024 层）
	inlineStack [32]byte
	heapStack   []byte
	stackLen    int

	// 顶层键集合（有界记录）：用于零全量缓存判断流式工具参数是否齐全 schema.required 必填字段。
	topLevelKeys    map[string]struct{}
	curKeyBuf       strings.Builder
	capturingKey    bool
	keyTooLong      bool
	curKeyUniBuf    [4]byte
	curKeyUniLen    uint8
	pendingHighSurr rune // 待与紧随的低代理项配对的 UTF-16 高代理项（0xD800..0xDBFF），0 表示无挂起
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func isJSONHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (s *toolArgumentState) fail() {
	s.invalid = true
	s.closed = false
}

func (s *toolArgumentState) pushContainer(ch byte) bool {
	if s.stackLen >= maxToolArgJSONDepth {
		s.fail()
		return false
	}
	if s.stackLen < len(s.inlineStack) {
		s.inlineStack[s.stackLen] = ch
	} else {
		s.heapStack = append(s.heapStack, ch)
	}
	s.stackLen++
	return true
}

func (s *toolArgumentState) topContainer() byte {
	if s.stackLen <= 0 {
		return 0
	}
	if s.stackLen <= len(s.inlineStack) {
		return s.inlineStack[s.stackLen-1]
	}
	return s.heapStack[s.stackLen-len(s.inlineStack)-1]
}

func (s *toolArgumentState) popContainer(want byte) bool {
	if s.stackLen <= 0 || s.topContainer() != want {
		s.fail()
		return false
	}
	if s.stackLen > len(s.inlineStack) {
		s.heapStack = s.heapStack[:len(s.heapStack)-1]
	}
	s.stackLen--
	if s.stackLen == 0 {
		s.closed = true
		s.expect = jsonExpectEOF
	} else {
		s.expect = jsonExpectCommaOrClose
	}
	return true
}

func (s *toolArgumentState) beginValue(c byte) {
	switch {
	case c == '{':
		if s.pushContainer('{') {
			s.expect = jsonExpectKeyOrObjClose
		}
	case c == '[':
		if s.pushContainer('[') {
			s.expect = jsonExpectValueOrArrClose
		}
	case c == '"':
		s.tok = jsonTokString
		s.strForKey = false
		s.escaped = false
		s.unicodeN = 0
	case c == '-':
		s.tok = jsonTokNumber
		s.numStage = jsonNumAfterMinus
	case c == '0':
		s.tok = jsonTokNumber
		s.numStage = jsonNumLeadingZero
	case c >= '1' && c <= '9':
		s.tok = jsonTokNumber
		s.numStage = jsonNumIntDigits
	case c == 't':
		s.tok = jsonTokLiteral
		s.litTarget = "true"
		s.litPos = 1
	case c == 'f':
		s.tok = jsonTokLiteral
		s.litTarget = "false"
		s.litPos = 1
	case c == 'n':
		s.tok = jsonTokLiteral
		s.litTarget = "null"
		s.litPos = 1
	default:
		s.fail()
	}
}

func (s *toolArgumentState) stepStructural(c byte) {
	if isJSONSpace(c) {
		return
	}
	s.hasContent = true
	switch s.expect {
	case jsonExpectObjOpen:
		if c != '{' {
			s.fail()
			return
		}
		s.started = true
		if s.pushContainer('{') {
			s.expect = jsonExpectKeyOrObjClose
		}
	case jsonExpectKeyOrObjClose:
		if c == '}' {
			s.popContainer('{')
			return
		}
		if c == '"' {
			s.tok = jsonTokString
			s.strForKey = true
			s.escaped = false
			s.unicodeN = 0
			s.beginTopLevelKeyCapture()
			return
		}
		s.fail()
	case jsonExpectKey:
		if c != '"' {
			s.fail()
			return
		}
		s.tok = jsonTokString
		s.strForKey = true
		s.escaped = false
		s.unicodeN = 0
		s.beginTopLevelKeyCapture()
	case jsonExpectColon:
		if c != ':' {
			s.fail()
			return
		}
		s.expect = jsonExpectValue
	case jsonExpectValue:
		s.beginValue(c)
	case jsonExpectValueOrArrClose:
		if c == ']' {
			s.popContainer('[')
			return
		}
		s.beginValue(c)
	case jsonExpectCommaOrClose:
		top := s.topContainer()
		switch c {
		case ',':
			if top == '{' {
				s.expect = jsonExpectKey
			} else if top == '[' {
				s.expect = jsonExpectValue
			} else {
				s.fail()
			}
		case '}':
			s.popContainer('{')
		case ']':
			s.popContainer('[')
		default:
			s.fail()
		}
	case jsonExpectEOF:
		s.fail()
	}
}

func (s *toolArgumentState) beginTopLevelKeyCapture() {
	s.curKeyBuf.Reset()
	s.keyTooLong = false
	s.curKeyUniLen = 0
	s.pendingHighSurr = 0
	s.capturingKey = s.stackLen == 1 && len(s.topLevelKeys) < maxTrackedTopLevelKeys
}

func (s *toolArgumentState) appendTopLevelKeyRune(r rune) {
	if !s.capturingKey || s.keyTooLong {
		return
	}
	if !utf8.ValidRune(r) {
		r = utf8.RuneError
	}
	n := utf8.RuneLen(r)
	if n < 0 {
		r = utf8.RuneError
		n = utf8.RuneLen(r)
	}
	if s.curKeyBuf.Len()+n > maxTrackedTopLevelKeyLen {
		s.keyTooLong = true
		return
	}
	s.curKeyBuf.WriteRune(r)
}

func (s *toolArgumentState) flushPendingTopLevelKeySurrogate() {
	if s.pendingHighSurr == 0 {
		return
	}
	s.pendingHighSurr = 0
	s.appendTopLevelKeyRune(utf8.RuneError)
}

func (s *toolArgumentState) appendTopLevelKeyByte(c byte) {
	if !s.capturingKey || s.keyTooLong {
		return
	}
	s.flushPendingTopLevelKeySurrogate()
	if s.keyTooLong {
		return
	}
	if s.curKeyBuf.Len() >= maxTrackedTopLevelKeyLen {
		s.keyTooLong = true
		return
	}
	s.curKeyBuf.WriteByte(c)
}

func (s *toolArgumentState) finishTopLevelKeyCapture() {
	if !s.capturingKey {
		s.pendingHighSurr = 0
		return
	}
	s.flushPendingTopLevelKeySurrogate()
	s.capturingKey = false
	if !s.keyTooLong {
		if s.topLevelKeys == nil {
			s.topLevelKeys = make(map[string]struct{}, 8)
		}
		if len(s.topLevelKeys) < maxTrackedTopLevelKeys {
			s.topLevelKeys[s.curKeyBuf.String()] = struct{}{}
		}
	}
	s.curKeyBuf.Reset()
	s.keyTooLong = false
	s.curKeyUniLen = 0
	s.pendingHighSurr = 0
}

func (s *toolArgumentState) stepString(c byte) {
	if s.unicodeN > 0 {
		if !isJSONHexDigit(c) {
			s.fail()
			return
		}
		if s.capturingKey && !s.keyTooLong && int(s.curKeyUniLen) < len(s.curKeyUniBuf) {
			s.curKeyUniBuf[s.curKeyUniLen] = c
			s.curKeyUniLen++
		}
		s.unicodeN--
		if s.unicodeN == 0 && s.capturingKey && !s.keyTooLong && s.curKeyUniLen == 4 {
			if code, err := strconv.ParseUint(string(s.curKeyUniBuf[:]), 16, 32); err == nil {
				r := rune(code)
				switch {
				case r >= 0xD800 && r <= 0xDBFF:
					// UTF-16 高代理项：若有前序孤立高代理项则先落盘为替换符，再暂存当前高代理项等待配对。
					s.flushPendingTopLevelKeySurrogate()
					if !s.keyTooLong {
						s.pendingHighSurr = r
					}
				case r >= 0xDC00 && r <= 0xDFFF:
					// UTF-16 低代理项：若存在挂起高代理项则合成完整码点，否则按孤立代理项写替换符。
					if s.pendingHighSurr != 0 {
						combined := utf16.DecodeRune(s.pendingHighSurr, r)
						s.pendingHighSurr = 0
						s.appendTopLevelKeyRune(combined)
					} else {
						s.appendTopLevelKeyRune(utf8.RuneError)
					}
				default:
					s.flushPendingTopLevelKeySurrogate()
					s.appendTopLevelKeyRune(r)
				}
			}
			s.curKeyUniLen = 0
		}
		return
	}
	if s.escaped {
		s.escaped = false
		switch c {
		case '"', '\\', '/':
			s.appendTopLevelKeyByte(c)
			return
		case 'b':
			s.appendTopLevelKeyByte('\b')
			return
		case 'f':
			s.appendTopLevelKeyByte('\f')
			return
		case 'n':
			s.appendTopLevelKeyByte('\n')
			return
		case 'r':
			s.appendTopLevelKeyByte('\r')
			return
		case 't':
			s.appendTopLevelKeyByte('\t')
			return
		case 'u':
			s.unicodeN = 4
			s.curKeyUniLen = 0
			return
		default:
			s.fail()
			return
		}
	}
	if c < 0x20 {
		// RFC 8259 禁止字符串内出现未转义控制字符（0x00..0x1F）。
		s.fail()
		return
	}
	if c == '\\' {
		s.escaped = true
		return
	}
	if c == '"' {
		s.tok = jsonTokNone
		if s.strForKey {
			s.finishTopLevelKeyCapture()
			s.expect = jsonExpectColon
		} else {
			s.expect = jsonExpectCommaOrClose
		}
		return
	}
	s.appendTopLevelKeyByte(c)
}

func (s *toolArgumentState) stepNumber(c byte) {
	switch s.numStage {
	case jsonNumAfterMinus:
		if c == '0' {
			s.numStage = jsonNumLeadingZero
		} else if c >= '1' && c <= '9' {
			s.numStage = jsonNumIntDigits
		} else {
			s.fail()
		}
	case jsonNumLeadingZero:
		switch {
		case c == '.':
			s.numStage = jsonNumAfterDot
		case c == 'e' || c == 'E':
			s.numStage = jsonNumAfterExp
		case isJSONSpace(c) || c == ',' || c == '}' || c == ']':
			s.tok = jsonTokNone
			s.expect = jsonExpectCommaOrClose
			s.stepStructural(c)
		default:
			s.fail()
		}
	case jsonNumIntDigits:
		switch {
		case c >= '0' && c <= '9':
			return
		case c == '.':
			s.numStage = jsonNumAfterDot
		case c == 'e' || c == 'E':
			s.numStage = jsonNumAfterExp
		case isJSONSpace(c) || c == ',' || c == '}' || c == ']':
			s.tok = jsonTokNone
			s.expect = jsonExpectCommaOrClose
			s.stepStructural(c)
		default:
			s.fail()
		}
	case jsonNumAfterDot:
		if c >= '0' && c <= '9' {
			s.numStage = jsonNumFracDigits
		} else {
			s.fail()
		}
	case jsonNumFracDigits:
		switch {
		case c >= '0' && c <= '9':
			return
		case c == 'e' || c == 'E':
			s.numStage = jsonNumAfterExp
		case isJSONSpace(c) || c == ',' || c == '}' || c == ']':
			s.tok = jsonTokNone
			s.expect = jsonExpectCommaOrClose
			s.stepStructural(c)
		default:
			s.fail()
		}
	case jsonNumAfterExp:
		if c == '+' || c == '-' {
			s.numStage = jsonNumAfterExpSign
		} else if c >= '0' && c <= '9' {
			s.numStage = jsonNumExpDigits
		} else {
			s.fail()
		}
	case jsonNumAfterExpSign:
		if c >= '0' && c <= '9' {
			s.numStage = jsonNumExpDigits
		} else {
			s.fail()
		}
	case jsonNumExpDigits:
		switch {
		case c >= '0' && c <= '9':
			return
		case isJSONSpace(c) || c == ',' || c == '}' || c == ']':
			s.tok = jsonTokNone
			s.expect = jsonExpectCommaOrClose
			s.stepStructural(c)
		default:
			s.fail()
		}
	}
}

func (s *toolArgumentState) stepLiteral(c byte) {
	if int(s.litPos) < len(s.litTarget) {
		if c != s.litTarget[s.litPos] {
			s.fail()
			return
		}
		s.litPos++
		if int(s.litPos) == len(s.litTarget) {
			s.tok = jsonTokNone
			s.expect = jsonExpectCommaOrClose
		}
		return
	}
	s.fail()
}

func (s *toolArgumentState) add(delta string) {
	if s.invalid || delta == "" {
		return
	}
	for i := 0; i < len(delta); i++ {
		c := delta[i]
		switch s.tok {
		case jsonTokNone:
			s.stepStructural(c)
		case jsonTokString:
			s.stepString(c)
		case jsonTokNumber:
			s.stepNumber(c)
		case jsonTokLiteral:
			s.stepLiteral(c)
		}
		if s.invalid {
			return
		}
	}
}

func (s *toolArgumentState) complete() bool {
	return s.started && s.closed && !s.invalid && s.tok == jsonTokNone && s.stackLen == 0 && s.expect == jsonExpectEOF
}

// hasTopLevelKey 判断已解析的顶层 JSON 对象是否包含指定键名。
func (s *toolArgumentState) hasTopLevelKey(key string) bool {
	if len(s.topLevelKeys) == 0 {
		return false
	}
	_, ok := s.topLevelKeys[key]
	return ok
}

// missingRequiredKeys 检查已解析的顶层 JSON 对象是否缺失 schema 声明的必填字段。
func (s *toolArgumentState) missingRequiredKeys(required []string) []string {
	if len(required) == 0 {
		return nil
	}
	var missing []string
	for _, k := range required {
		if !s.hasTopLevelKey(k) {
			missing = append(missing, k)
		}
	}
	return missing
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
