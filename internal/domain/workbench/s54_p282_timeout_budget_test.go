package workbench

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// TestS54P282WSTerminalTimeoutExcludesDBMigration 验证交互终端测试不把建库/43步迁移计入短超时握手预算。
func TestS54P282WSTerminalTimeoutExcludesDBMigration(t *testing.T) {
	files := []string{
		"r45_workbench_audit_fixes_test.go",
		"r29_workbench_fixes_test.go",
		"r33_integrity_test.go",
		"v27_ws_terminal_fix_test.go",
		"s53_ws_exec_error_test.go",
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("解析测试文件 %s 失败: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			block, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			// 在同一代码块中，如果先出现 context.WithTimeout 且随后同级语句才调用建库夹具，则说明建库迁移占用了短超时预算。
			timeoutPos := token.NoPos
			for _, stmt := range block.List {
				hasTimeout := false
				hasDBSetup := false
				ast.Inspect(stmt, func(sn ast.Node) bool {
					// 跳过嵌套闭包与子代码块，交由外层 Inspect 独立检查。
					if _, isFunc := sn.(*ast.FuncLit); isFunc {
						return false
					}
					if _, isBlock := sn.(*ast.BlockStmt); isBlock {
						return false
					}
					call, isCall := sn.(*ast.CallExpr)
					if !isCall {
						return true
					}
					switch fun := call.Fun.(type) {
					case *ast.SelectorExpr:
						if id, ok := fun.X.(*ast.Ident); ok && id.Name == "context" && fun.Sel.Name == "WithTimeout" {
							hasTimeout = true
						}
						if id, ok := fun.X.(*ast.Ident); ok && id.Name == "db" && fun.Sel.Name == "Open" {
							hasDBSetup = true
						}
					case *ast.Ident:
						if fun.Name == "newR45TestEnv" || fun.Name == "newV27WSTerminalFixture" {
							hasDBSetup = true
						}
					}
					return true
				})
				if hasTimeout {
					timeoutPos = stmt.Pos()
				}
				if hasDBSetup && timeoutPos.IsValid() {
					// 检查语句本身不是建库后另起子上下文前的那句（若同块内先开超时再建库即告警）。
					tLine := fset.Position(timeoutPos).Line
					dLine := fset.Position(stmt.Pos()).Line
					if dLine > tLine {
						t.Errorf("%s:%d 在短超时上下文（第 %d 行）之后才初始化测试数据库，竞态检测下易超时假红",
							strings.TrimSpace(name), dLine, tLine)
					}
				}
			}
			return true
		})
	}
}
