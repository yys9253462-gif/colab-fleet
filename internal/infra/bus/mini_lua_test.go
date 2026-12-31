// 本文件为测试用内存 RESP 服务端提供轻量级 Lua 5.1 脚本执行器，
// 用于在无外部依赖条件下真实执行 releaseLockScript、extendLockScript 与 incrWindowScript，
// 并严格校验 Redis 5/6 非确定性命令后写操作的复制规则及 WRONGTYPE 语义。
package bus

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type miniHashEntry struct {
	fields map[string]string
	expire time.Time
}

type miniZSetEntry struct {
	scores map[string]float64
	expire time.Time
}

type miniZSetItem struct {
	member string
	score  float64
}

func sortedMiniZSetItems(scores map[string]float64) []miniZSetItem {
	items := make([]miniZSetItem, 0, len(scores))
	for m, sc := range scores {
		items = append(items, miniZSetItem{member: m, score: sc})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score < items[j].score
		}
		return items[i].member < items[j].member
	})
	return items
}

func parseMiniZSetBound(raw string) (val float64, exclusive bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, errors.New("ZSET 分数边界不能为空")
	}
	if strings.HasPrefix(s, "(") {
		exclusive = true
		s = s[1:]
	}
	switch strings.ToLower(s) {
	case "-inf":
		return math.Inf(-1), exclusive, nil
	case "+inf", "inf":
		return math.Inf(1), exclusive, nil
	}
	f, pErr := strconv.ParseFloat(s, 64)
	if pErr != nil {
		return 0, false, fmt.Errorf("ERR min or max is not a float: %s", raw)
	}
	return f, exclusive, nil
}

type luaTokenKind int

const (
	luaTokEOF luaTokenKind = iota
	luaTokIdent
	luaTokNumber
	luaTokString
	luaTokSymbol
)

type luaToken struct {
	kind luaTokenKind
	text string
}

func lexMiniLua(src string) ([]luaToken, error) {
	var tokens []luaToken
	for i := 0; i < len(src); {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if ch == '-' && i+1 < len(src) && src[i+1] == '-' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote := ch
			i++
			var sb strings.Builder
			closed := false
			for i < len(src) {
				c := src[i]
				i++
				if c == '\\' && i < len(src) {
					esc := src[i]
					i++
					switch esc {
					case 'n':
						sb.WriteByte('\n')
					case 'r':
						sb.WriteByte('\r')
					case 't':
						sb.WriteByte('\t')
					default:
						sb.WriteByte(esc)
					}
					continue
				}
				if c == quote {
					closed = true
					break
				}
				sb.WriteByte(c)
			}
			if !closed {
				return nil, errors.New("Lua 字符串字面量未闭合")
			}
			tokens = append(tokens, luaToken{kind: luaTokString, text: sb.String()})
			continue
		}
		if ch >= '0' && ch <= '9' {
			start := i
			for i < len(src) && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.') {
				i++
			}
			tokens = append(tokens, luaToken{kind: luaTokNumber, text: src[start:i]})
			continue
		}
		if unicode.IsLetter(rune(ch)) || ch == '_' {
			start := i
			for i < len(src) && (unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i])) || src[i] == '_') {
				i++
			}
			tokens = append(tokens, luaToken{kind: luaTokIdent, text: src[start:i]})
			continue
		}
		if i+1 < len(src) {
			two := src[i : i+2]
			if two == "==" || two == "~=" || two == "<=" || two == ">=" || two == ".." {
				tokens = append(tokens, luaToken{kind: luaTokSymbol, text: two})
				i += 2
				continue
			}
		}
		if strings.ContainsRune("+-*/%<>()[]{},.;=", rune(ch)) {
			tokens = append(tokens, luaToken{kind: luaTokSymbol, text: string(ch)})
			i++
			continue
		}
		return nil, fmt.Errorf("Lua 词法解析遇到未知字符 %q", ch)
	}
	tokens = append(tokens, luaToken{kind: luaTokEOF})
	return tokens, nil
}

type luaFunc func(args []any) (any, error)

type luaReturnSignal struct {
	val any
}

type miniLuaVM struct {
	tokens  []luaToken
	pos     int
	globals map[string]any
	scopes  []map[string]any
}

func newMiniLuaVM(tokens []luaToken, globals map[string]any) *miniLuaVM {
	return &miniLuaVM{
		tokens:  tokens,
		globals: globals,
		scopes:  []map[string]any{{}},
	}
}

func (vm *miniLuaVM) peek() luaToken {
	if vm.pos >= len(vm.tokens) {
		return luaToken{kind: luaTokEOF}
	}
	return vm.tokens[vm.pos]
}

func (vm *miniLuaVM) next() luaToken {
	t := vm.peek()
	if vm.pos < len(vm.tokens) {
		vm.pos++
	}
	return t
}

func (vm *miniLuaVM) match(kind luaTokenKind, text string) bool {
	t := vm.peek()
	if t.kind == kind && t.text == text {
		vm.pos++
		return true
	}
	return false
}

func (vm *miniLuaVM) expect(kind luaTokenKind, text string) error {
	t := vm.next()
	if t.kind != kind || t.text != text {
		return fmt.Errorf("Lua 语法错误：期望 %q，实际 %q", text, t.text)
	}
	return nil
}

func (vm *miniLuaVM) pushScope() {
	vm.scopes = append(vm.scopes, map[string]any{})
}

func (vm *miniLuaVM) popScope() {
	if len(vm.scopes) > 1 {
		vm.scopes = vm.scopes[:len(vm.scopes)-1]
	}
}

func (vm *miniLuaVM) defineLocal(name string, val any) {
	vm.scopes[len(vm.scopes)-1][name] = val
}

func (vm *miniLuaVM) setVar(name string, val any) {
	for i := len(vm.scopes) - 1; i >= 0; i-- {
		if _, ok := vm.scopes[i][name]; ok {
			vm.scopes[i][name] = val
			return
		}
	}
	vm.globals[name] = val
}

func (vm *miniLuaVM) getVar(name string) any {
	for i := len(vm.scopes) - 1; i >= 0; i-- {
		if v, ok := vm.scopes[i][name]; ok {
			return v
		}
	}
	return vm.globals[name]
}

func (vm *miniLuaVM) run() (any, error) {
	ret, err := vm.execBlock(true)
	if err != nil {
		return nil, err
	}
	if ret != nil {
		return ret.val, nil
	}
	return nil, nil
}

func (vm *miniLuaVM) execBlock(exec bool) (*luaReturnSignal, error) {
	if exec {
		vm.pushScope()
		defer vm.popScope()
	}
	for {
		t := vm.peek()
		if t.kind == luaTokEOF {
			return nil, nil
		}
		if t.kind == luaTokIdent && (t.text == "end" || t.text == "else" || t.text == "elseif") {
			return nil, nil
		}
		if vm.match(luaTokSymbol, ";") {
			continue
		}
		sig, err := vm.execStmt(exec)
		if err != nil {
			return nil, err
		}
		if sig != nil {
			return sig, nil
		}
	}
}

func (vm *miniLuaVM) execStmt(exec bool) (*luaReturnSignal, error) {
	t := vm.peek()
	if t.kind == luaTokIdent && t.text == "local" {
		vm.next()
		nameTok := vm.next()
		if nameTok.kind != luaTokIdent {
			return nil, fmt.Errorf("Lua 语法错误：local 后需要变量名，实际 %q", nameTok.text)
		}
		var val any
		if vm.match(luaTokSymbol, "=") {
			v, err := vm.evalExpr(exec)
			if err != nil {
				return nil, err
			}
			val = v
		}
		if exec {
			vm.defineLocal(nameTok.text, val)
		}
		return nil, nil
	}
	if t.kind == luaTokIdent && t.text == "return" {
		vm.next()
		nxt := vm.peek()
		var val any
		if nxt.kind != luaTokEOF && !(nxt.kind == luaTokIdent && (nxt.text == "end" || nxt.text == "else" || nxt.text == "elseif")) && !(nxt.kind == luaTokSymbol && nxt.text == ";") {
			v, err := vm.evalExpr(exec)
			if err != nil {
				return nil, err
			}
			val = v
		}
		if exec {
			return &luaReturnSignal{val: val}, nil
		}
		return nil, nil
	}
	if t.kind == luaTokIdent && t.text == "if" {
		return vm.execIf(exec)
	}
	if t.kind == luaTokIdent && vm.pos+1 < len(vm.tokens) && vm.tokens[vm.pos+1].kind == luaTokSymbol && vm.tokens[vm.pos+1].text == "=" {
		name := vm.next().text
		vm.next() // 消耗 '='
		val, err := vm.evalExpr(exec)
		if err != nil {
			return nil, err
		}
		if exec {
			vm.setVar(name, val)
		}
		return nil, nil
	}
	_, err := vm.evalExpr(exec)
	return nil, err
}

func (vm *miniLuaVM) execIf(exec bool) (*luaReturnSignal, error) {
	vm.next() // 消耗 'if'
	cond, err := vm.evalExpr(exec)
	if err != nil {
		return nil, err
	}
	if err := vm.expect(luaTokIdent, "then"); err != nil {
		return nil, err
	}
	matched := exec && luaTruthy(cond)
	sig, err := vm.execBlock(matched)
	if err != nil {
		return nil, err
	}
	anyMatched := matched
	var finalSig *luaReturnSignal
	if sig != nil {
		finalSig = sig
	}

	for vm.match(luaTokIdent, "elseif") {
		evalCond := exec && !anyMatched && finalSig == nil
		c, err := vm.evalExpr(evalCond)
		if err != nil {
			return nil, err
		}
		if err := vm.expect(luaTokIdent, "then"); err != nil {
			return nil, err
		}
		branchExec := evalCond && luaTruthy(c)
		s, err := vm.execBlock(branchExec)
		if err != nil {
			return nil, err
		}
		if branchExec {
			anyMatched = true
		}
		if s != nil {
			finalSig = s
		}
	}
	if vm.match(luaTokIdent, "else") {
		elseExec := exec && !anyMatched && finalSig == nil
		s, err := vm.execBlock(elseExec)
		if err != nil {
			return nil, err
		}
		if s != nil {
			finalSig = s
		}
	}
	if err := vm.expect(luaTokIdent, "end"); err != nil {
		return nil, err
	}
	return finalSig, nil
}

func (vm *miniLuaVM) evalExpr(exec bool) (any, error) {
	return vm.evalOr(exec)
}

func (vm *miniLuaVM) evalOr(exec bool) (any, error) {
	left, err := vm.evalAnd(exec)
	if err != nil {
		return nil, err
	}
	for vm.match(luaTokIdent, "or") {
		needRight := exec && !luaTruthy(left)
		right, err := vm.evalAnd(needRight)
		if err != nil {
			return nil, err
		}
		if exec && !luaTruthy(left) {
			left = right
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalAnd(exec bool) (any, error) {
	left, err := vm.evalCmp(exec)
	if err != nil {
		return nil, err
	}
	for vm.match(luaTokIdent, "and") {
		needRight := exec && luaTruthy(left)
		right, err := vm.evalCmp(needRight)
		if err != nil {
			return nil, err
		}
		if exec && luaTruthy(left) {
			left = right
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalCmp(exec bool) (any, error) {
	left, err := vm.evalConcat(exec)
	if err != nil {
		return nil, err
	}
	for {
		t := vm.peek()
		if t.kind != luaTokSymbol || (t.text != "==" && t.text != "~=" && t.text != "<" && t.text != "<=" && t.text != ">" && t.text != ">=") {
			break
		}
		op := vm.next().text
		right, err := vm.evalConcat(exec)
		if err != nil {
			return nil, err
		}
		if !exec {
			continue
		}
		switch op {
		case "==":
			left = luaEqual(left, right)
		case "~=":
			left = !luaEqual(left, right)
		default:
			lf, ok1 := luaToFloat(left)
			rf, ok2 := luaToFloat(right)
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("Lua 比较运算类型无效：%T %s %T", left, op, right)
			}
			switch op {
			case "<":
				left = lf < rf
			case "<=":
				left = lf <= rf
			case ">":
				left = lf > rf
			case ">=":
				left = lf >= rf
			}
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalConcat(exec bool) (any, error) {
	left, err := vm.evalAdd(exec)
	if err != nil {
		return nil, err
	}
	for vm.match(luaTokSymbol, "..") {
		right, err := vm.evalAdd(exec)
		if err != nil {
			return nil, err
		}
		if exec {
			left = luaToString(left) + luaToString(right)
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalAdd(exec bool) (any, error) {
	left, err := vm.evalMul(exec)
	if err != nil {
		return nil, err
	}
	for {
		t := vm.peek()
		if t.kind != luaTokSymbol || (t.text != "+" && t.text != "-") {
			break
		}
		op := vm.next().text
		right, err := vm.evalMul(exec)
		if err != nil {
			return nil, err
		}
		if !exec {
			continue
		}
		lf, ok1 := luaToFloat(left)
		rf, ok2 := luaToFloat(right)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("Lua 加减运算类型无效：%v %s %v", left, op, right)
		}
		if op == "+" {
			left = lf + rf
		} else {
			left = lf - rf
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalMul(exec bool) (any, error) {
	left, err := vm.evalUnary(exec)
	if err != nil {
		return nil, err
	}
	for {
		t := vm.peek()
		if t.kind != luaTokSymbol || (t.text != "*" && t.text != "/" && t.text != "%") {
			break
		}
		op := vm.next().text
		right, err := vm.evalUnary(exec)
		if err != nil {
			return nil, err
		}
		if !exec {
			continue
		}
		lf, ok1 := luaToFloat(left)
		rf, ok2 := luaToFloat(right)
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("Lua 乘除取模运算类型无效：%v %s %v", left, op, right)
		}
		switch op {
		case "*":
			left = lf * rf
		case "/":
			left = lf / rf
		case "%":
			left = lf - math.Floor(lf/rf)*rf
		}
	}
	return left, nil
}

func (vm *miniLuaVM) evalUnary(exec bool) (any, error) {
	if vm.match(luaTokIdent, "not") {
		v, err := vm.evalUnary(exec)
		if err != nil {
			return nil, err
		}
		if !exec {
			return nil, nil
		}
		return !luaTruthy(v), nil
	}
	if vm.match(luaTokSymbol, "-") {
		v, err := vm.evalUnary(exec)
		if err != nil {
			return nil, err
		}
		if !exec {
			return nil, nil
		}
		f, ok := luaToFloat(v)
		if !ok {
			return nil, fmt.Errorf("Lua 负号运算类型无效：%v", v)
		}
		return -f, nil
	}
	return vm.evalPostfix(exec)
}

func (vm *miniLuaVM) evalPostfix(exec bool) (any, error) {
	val, err := vm.evalPrimary(exec)
	if err != nil {
		return nil, err
	}
	for {
		if vm.match(luaTokSymbol, ".") {
			fieldTok := vm.next()
			if fieldTok.kind != luaTokIdent {
				return nil, fmt.Errorf("Lua 语法错误：点号后需要字段名，实际 %q", fieldTok.text)
			}
			if exec {
				tbl, ok := val.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("Lua 对非表类型读取字段 %q", fieldTok.text)
				}
				val = tbl[fieldTok.text]
			}
			continue
		}
		if vm.match(luaTokSymbol, "[") {
			idxVal, err := vm.evalExpr(exec)
			if err != nil {
				return nil, err
			}
			if err := vm.expect(luaTokSymbol, "]"); err != nil {
				return nil, err
			}
			if exec {
				switch tbl := val.(type) {
				case []any:
					f, ok := luaToFloat(idxVal)
					if !ok {
						val = nil
					} else {
						idx := int(f) - 1
						if idx >= 0 && idx < len(tbl) {
							val = tbl[idx]
						} else {
							val = nil
						}
					}
				case map[string]any:
					val = tbl[luaToString(idxVal)]
				default:
					return nil, fmt.Errorf("Lua 对不支持索引的类型 %T 执行下标访问", val)
				}
			}
			continue
		}
		if vm.match(luaTokSymbol, "(") {
			var args []any
			if !vm.match(luaTokSymbol, ")") {
				for {
					a, err := vm.evalExpr(exec)
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					if vm.match(luaTokSymbol, ",") {
						continue
					}
					if err := vm.expect(luaTokSymbol, ")"); err != nil {
						return nil, err
					}
					break
				}
			}
			if exec {
				fn, ok := val.(luaFunc)
				if !ok {
					return nil, fmt.Errorf("Lua 尝试调用非函数值 %T", val)
				}
				res, err := fn(args)
				if err != nil {
					return nil, err
				}
				val = res
			}
			continue
		}
		break
	}
	return val, nil
}

func (vm *miniLuaVM) evalPrimary(exec bool) (any, error) {
	t := vm.next()
	switch t.kind {
	case luaTokNumber:
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, err
		}
		return f, nil
	case luaTokString:
		return t.text, nil
	case luaTokIdent:
		switch t.text {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "nil":
			return nil, nil
		default:
			if !exec {
				return nil, nil
			}
			return vm.getVar(t.text), nil
		}
	case luaTokSymbol:
		if t.text == "(" {
			v, err := vm.evalExpr(exec)
			if err != nil {
				return nil, err
			}
			if err := vm.expect(luaTokSymbol, ")"); err != nil {
				return nil, err
			}
			return v, nil
		}
		if t.text == "{" {
			var arr []any
			if !vm.match(luaTokSymbol, "}") {
				for {
					v, err := vm.evalExpr(exec)
					if err != nil {
						return nil, err
					}
					arr = append(arr, v)
					if vm.match(luaTokSymbol, ",") {
						if vm.match(luaTokSymbol, "}") {
							break
						}
						continue
					}
					if err := vm.expect(luaTokSymbol, "}"); err != nil {
						return nil, err
					}
					break
				}
			}
			return arr, nil
		}
	}
	return nil, fmt.Errorf("Lua 语法错误：意外记号 %q", t.text)
}

func luaTruthy(v any) bool {
	if v == nil {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return true
}

func luaEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	switch x := a.(type) {
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	default:
		return false
	}
}

func luaToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func luaToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if math.Trunc(x) == x && math.Abs(x) < 1e14 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', 14, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case nil:
		return "nil"
	default:
		return fmt.Sprintf("%v", v)
	}
}

func encodeMiniLuaRESP(v any) string {
	switch x := v.(type) {
	case nil:
		return "$-1\r\n"
	case bool:
		if !x {
			return "$-1\r\n"
		}
		return ":1\r\n"
	case float64:
		return fmt.Sprintf(":%d\r\n", int64(math.Trunc(x)))
	case int64:
		return fmt.Sprintf(":%d\r\n", x)
	case string:
		return fmt.Sprintf("$%d\r\n%s\r\n", len(x), x)
	case []any:
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("*%d\r\n", len(x)))
		for _, elem := range x {
			sb.WriteString(encodeMiniLuaRESP(elem))
		}
		return sb.String()
	default:
		s := fmt.Sprintf("%v", v)
		return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s)
	}
}

func (s *miniRedisServer) now() time.Time {
	s.mu.Lock()
	fn := s.nowFn
	s.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (s *miniRedisServer) nowLocked() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *miniRedisServer) purgeIfExpiredLocked(key string, now time.Time) {
	if entry, ok := s.kv[key]; ok && !entry.expire.IsZero() && !entry.expire.After(now) {
		delete(s.kv, key)
	}
	if entry, ok := s.hashes[key]; ok && !entry.expire.IsZero() && !entry.expire.After(now) {
		delete(s.hashes, key)
	}
	if entry, ok := s.zsets[key]; ok && !entry.expire.IsZero() && !entry.expire.After(now) {
		delete(s.zsets, key)
	}
}

// evalLuaScript 在持锁状态下原子执行客户端通过 EVAL 提交的 Lua 脚本，并校验 Redis 5/6 复制模式规则。
func (s *miniRedisServer) evalLuaScript(script string, keys, argv []string) (any, error) {
	tokens, err := lexMiniLua(script)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	replicateCommandsCalled := false
	calledNonDeterministic := false
	calledWriteCommand := false

	redisLib := map[string]any{
		"call": luaFunc(func(args []any) (any, error) {
			if len(args) == 0 {
				return nil, errors.New("redis.call 缺少命令名称")
			}
			cmd := strings.ToUpper(luaToString(args[0]))
			cmdArgs := make([]string, 0, len(args)-1)
			for _, a := range args[1:] {
				cmdArgs = append(cmdArgs, luaToString(a))
			}
			return s.execRedisCmdInLuaLocked(cmd, cmdArgs, &replicateCommandsCalled, &calledNonDeterministic, &calledWriteCommand)
		}),
	}
	if !s.hideReplicateCommands {
		redisLib["replicate_commands"] = luaFunc(func(_ []any) (any, error) {
			if calledWriteCommand {
				return false, nil
			}
			replicateCommandsCalled = true
			return true, nil
		})
	}

	keysArr := make([]any, len(keys))
	for i, k := range keys {
		keysArr[i] = k
	}
	argvArr := make([]any, len(argv))
	for i, a := range argv {
		argvArr[i] = a
	}

	globals := map[string]any{
		"KEYS":  keysArr,
		"ARGV":  argvArr,
		"redis": redisLib,
		"tonumber": luaFunc(func(args []any) (any, error) {
			if len(args) == 0 {
				return nil, nil
			}
			f, ok := luaToFloat(args[0])
			if !ok {
				return nil, nil
			}
			return f, nil
		}),
		"tostring": luaFunc(func(args []any) (any, error) {
			if len(args) == 0 {
				return "nil", nil
			}
			return luaToString(args[0]), nil
		}),
		"math": map[string]any{
			"floor": luaFunc(func(args []any) (any, error) {
				if len(args) == 0 {
					return nil, errors.New("math.floor 缺少参数")
				}
				f, ok := luaToFloat(args[0])
				if !ok {
					return nil, errors.New("math.floor 参数必须为数值")
				}
				return math.Floor(f), nil
			}),
		},
		"string": map[string]any{
			"format": luaFunc(func(args []any) (any, error) {
				if len(args) == 0 {
					return nil, errors.New("string.format 缺少格式串")
				}
				formatStr := luaToString(args[0])
				if formatStr == "%.0f" && len(args) >= 2 {
					f, ok := luaToFloat(args[1])
					if !ok {
						return nil, errors.New("string.format %.0f 参数必须为数值")
					}
					return fmt.Sprintf("%.0f", f), nil
				}
				fmtArgs := make([]any, 0, len(args)-1)
				for _, a := range args[1:] {
					fmtArgs = append(fmtArgs, a)
				}
				return fmt.Sprintf(formatStr, fmtArgs...), nil
			}),
		},
	}

	vm := newMiniLuaVM(tokens, globals)
	return vm.run()
}

func (s *miniRedisServer) execRedisCmdInLuaLocked(
	cmd string,
	args []string,
	replicateCommandsCalled *bool,
	calledNonDeterministic *bool,
	calledWriteCommand *bool,
) (any, error) {
	isWrite := false
	switch cmd {
	case "INCR", "DEL", "SET", "PEXPIRE", "HSET", "HINCRBY", "ZADD", "ZREMRANGEBYSCORE":
		isWrite = true
	}
	if isWrite {
		if s.strictRedis6Replication && *calledNonDeterministic && !*replicateCommandsCalled {
			return nil, errors.New("Write commands not allowed after non deterministic commands. Call redis.replicate_commands() at the start of your script in order to switch to single commands replication mode.")
		}
		*calledWriteCommand = true
	}

	now := s.nowLocked()
	switch cmd {
	case "TIME":
		*calledNonDeterministic = true
		return []any{
			strconv.FormatInt(now.Unix(), 10),
			strconv.FormatInt(int64(now.Nanosecond()/1000), 10),
		}, nil

	case "GET":
		if len(args) != 1 {
			return nil, errors.New("GET 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isZSet := s.zsets[key]; isZSet {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.kv[key]
		if !ok {
			return false, nil
		}
		return entry.val, nil

	case "DEL":
		if len(args) < 1 {
			return nil, errors.New("DEL 参数数量错误")
		}
		var deleted float64
		for _, key := range args {
			s.purgeIfExpiredLocked(key, now)
			if _, ok := s.kv[key]; ok {
				delete(s.kv, key)
				deleted++
			}
			if _, ok := s.hashes[key]; ok {
				delete(s.hashes, key)
				deleted++
			}
			if _, ok := s.zsets[key]; ok {
				delete(s.zsets, key)
				deleted++
			}
		}
		return deleted, nil

	case "INCR":
		if len(args) != 1 {
			return nil, errors.New("INCR 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isZSet := s.zsets[key]; isZSet {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry := s.kv[key]
		var n int64
		if entry.val != "" {
			parsed, err := strconv.ParseInt(entry.val, 10, 64)
			if err != nil {
				return nil, errors.New("ERR value is not an integer or out of range")
			}
			n = parsed
		}
		n++
		entry.val = strconv.FormatInt(n, 10)
		s.kv[key] = entry
		return float64(n), nil

	case "HGET":
		if len(args) != 2 {
			return nil, errors.New("HGET 参数数量错误")
		}
		key, field := args[0], args[1]
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isZSet := s.zsets[key]; isZSet {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.hashes[key]
		if !ok {
			return false, nil
		}
		val, exists := entry.fields[field]
		if !exists {
			return false, nil
		}
		return val, nil

	case "HSET":
		if len(args) < 3 || (len(args)-1)%2 != 0 {
			return nil, errors.New("HSET 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isZSet := s.zsets[key]; isZSet {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.hashes[key]
		if !ok || entry.fields == nil {
			entry.fields = map[string]string{}
		}
		var added float64
		for i := 1; i+1 < len(args); i += 2 {
			if _, exists := entry.fields[args[i]]; !exists {
				added++
			}
			entry.fields[args[i]] = args[i+1]
		}
		s.hashes[key] = entry
		return added, nil

	case "HINCRBY":
		if len(args) != 3 {
			return nil, errors.New("HINCRBY 参数数量错误")
		}
		key, field := args[0], args[1]
		delta, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return nil, errors.New("ERR value is not an integer or out of range")
		}
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isZSet := s.zsets[key]; isZSet {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.hashes[key]
		if !ok || entry.fields == nil {
			entry.fields = map[string]string{}
		}
		var cur int64
		if raw, exists := entry.fields[field]; exists && raw != "" {
			parsed, pErr := strconv.ParseInt(raw, 10, 64)
			if pErr != nil {
				return nil, errors.New("ERR hash value is not an integer")
			}
			cur = parsed
		}
		cur += delta
		entry.fields[field] = strconv.FormatInt(cur, 10)
		s.hashes[key] = entry
		return float64(cur), nil

	case "PEXPIRE":
		if len(args) != 2 {
			return nil, errors.New("PEXPIRE 参数数量错误")
		}
		key := args[0]
		ms, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return nil, errors.New("ERR value is not an integer or out of range")
		}
		s.purgeIfExpiredLocked(key, now)
		if entry, ok := s.kv[key]; ok {
			if ms <= 0 {
				delete(s.kv, key)
			} else {
				entry.expire = now.Add(time.Duration(ms)*time.Millisecond + s.expireLag)
				s.kv[key] = entry
			}
			return float64(1), nil
		}
		if entry, ok := s.hashes[key]; ok {
			if ms <= 0 {
				delete(s.hashes, key)
			} else {
				entry.expire = now.Add(time.Duration(ms)*time.Millisecond + s.expireLag)
				s.hashes[key] = entry
			}
			return float64(1), nil
		}
		if entry, ok := s.zsets[key]; ok {
			if ms <= 0 {
				delete(s.zsets, key)
			} else {
				entry.expire = now.Add(time.Duration(ms)*time.Millisecond + s.expireLag)
				s.zsets[key] = entry
			}
			return float64(1), nil
		}
		return float64(0), nil

	case "PTTL":
		if len(args) != 1 {
			return nil, errors.New("PTTL 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if entry, ok := s.kv[key]; ok {
			if entry.expire.IsZero() {
				return float64(-1), nil
			}
			rem := entry.expire.Sub(now).Milliseconds()
			if rem < 0 {
				rem = 0
			}
			return float64(rem), nil
		}
		if entry, ok := s.hashes[key]; ok {
			if entry.expire.IsZero() {
				return float64(-1), nil
			}
			rem := entry.expire.Sub(now).Milliseconds()
			if rem < 0 {
				rem = 0
			}
			return float64(rem), nil
		}
		if entry, ok := s.zsets[key]; ok {
			if entry.expire.IsZero() {
				return float64(-1), nil
			}
			rem := entry.expire.Sub(now).Milliseconds()
			if rem < 0 {
				rem = 0
			}
			return float64(rem), nil
		}
		return float64(-2), nil

	case "ZADD":
		if len(args) < 3 || (len(args)-1)%2 != 0 {
			return nil, errors.New("ZADD 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if s.zsets == nil {
			s.zsets = map[string]miniZSetEntry{}
		}
		entry, ok := s.zsets[key]
		if !ok || entry.scores == nil {
			entry.scores = map[string]float64{}
		}
		var added float64
		for i := 1; i+1 < len(args); i += 2 {
			sc, pErr := strconv.ParseFloat(args[i], 64)
			if pErr != nil {
				return nil, errors.New("ERR value is not a valid float")
			}
			mem := args[i+1]
			if _, exists := entry.scores[mem]; !exists {
				added++
			}
			entry.scores[mem] = sc
		}
		s.zsets[key] = entry
		return added, nil

	case "ZCARD":
		if len(args) != 1 {
			return nil, errors.New("ZCARD 参数数量错误")
		}
		key := args[0]
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.zsets[key]
		if !ok {
			return float64(0), nil
		}
		return float64(len(entry.scores)), nil

	case "ZREMRANGEBYSCORE":
		if len(args) != 3 {
			return nil, errors.New("ZREMRANGEBYSCORE 参数数量错误")
		}
		key := args[0]
		minVal, minEx, err := parseMiniZSetBound(args[1])
		if err != nil {
			return nil, err
		}
		maxVal, maxEx, err := parseMiniZSetBound(args[2])
		if err != nil {
			return nil, err
		}
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.zsets[key]
		if !ok {
			return float64(0), nil
		}
		var removed float64
		for mem, sc := range entry.scores {
			aboveMin := sc >= minVal
			if minEx {
				aboveMin = sc > minVal
			}
			belowMax := sc <= maxVal
			if maxEx {
				belowMax = sc < maxVal
			}
			if aboveMin && belowMax {
				delete(entry.scores, mem)
				removed++
			}
		}
		if len(entry.scores) == 0 {
			delete(s.zsets, key)
		} else {
			s.zsets[key] = entry
		}
		return removed, nil

	case "ZRANGE", "ZREVRANGE":
		if len(args) < 3 || len(args) > 4 {
			return nil, fmt.Errorf("%s 参数数量错误", cmd)
		}
		key := args[0]
		startIdx, err1 := strconv.Atoi(args[1])
		stopIdx, err2 := strconv.Atoi(args[2])
		if err1 != nil || err2 != nil {
			return nil, errors.New("ERR value is not an integer or out of range")
		}
		withScores := len(args) == 4 && strings.EqualFold(args[3], "WITHSCORES")
		s.purgeIfExpiredLocked(key, now)
		if _, isStr := s.kv[key]; isStr {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if _, isHash := s.hashes[key]; isHash {
			return nil, errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		entry, ok := s.zsets[key]
		if !ok || len(entry.scores) == 0 {
			return []any{}, nil
		}
		items := sortedMiniZSetItems(entry.scores)
		if cmd == "ZREVRANGE" {
			for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
				items[i], items[j] = items[j], items[i]
			}
		}
		n := len(items)
		if startIdx < 0 {
			startIdx = n + startIdx
		}
		if stopIdx < 0 {
			stopIdx = n + stopIdx
		}
		if startIdx < 0 {
			startIdx = 0
		}
		if stopIdx >= n {
			stopIdx = n - 1
		}
		if startIdx > stopIdx || startIdx >= n {
			return []any{}, nil
		}
		out := make([]any, 0, (stopIdx-startIdx+1)*2)
		for i := startIdx; i <= stopIdx; i++ {
			out = append(out, items[i].member)
			if withScores {
				out = append(out, strconv.FormatFloat(items[i].score, 'f', -1, 64))
			}
		}
		return out, nil

	default:
		return nil, fmt.Errorf("测试服务端不支持的 Lua Redis 命令：%s", cmd)
	}
}
