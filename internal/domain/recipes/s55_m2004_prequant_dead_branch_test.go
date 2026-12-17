package recipes

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestS55M2004IsPrequantizedRepoSinglePassWithoutDeadSwitch 验证 M20-04：
// isPrequantizedRepo 在顶层调用 detectNativePrequantQuant 后不得残留恒假 switch 死分支与重复正则重算，
// 且对全部原生预量化与普通仓库在任意 defaultQuant 入参下均返回精确判定。
func TestS55M2004IsPrequantizedRepoSinglePassWithoutDeadSwitch(t *testing.T) {
	t.Run("语法树核验无恒假switch死分支且仅单次调用detectNativePrequantQuant", func(t *testing.T) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "deploy.go", nil, 0)
		if err != nil {
			t.Fatalf("解析 deploy.go 失败: %v", err)
		}
		var fn *ast.FuncDecl
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "isPrequantizedRepo" {
				fn = fd
				break
			}
		}
		if fn == nil || fn.Body == nil {
			t.Fatalf("未在 deploy.go 中找到 isPrequantizedRepo 函数定义")
		}
		detectCalls := 0
		switchCount := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "detectNativePrequantQuant" {
					detectCalls++
				}
			case *ast.SwitchStmt:
				switchCount++
			}
			return true
		})
		if switchCount != 0 {
			t.Errorf("isPrequantizedRepo 不得残留恒假 switch 死分支，实际 switch 数量=%d", switchCount)
		}
		if detectCalls != 1 {
			t.Errorf("isPrequantizedRepo 应仅单次调用 detectNativePrequantQuant，实际调用次数=%d", detectCalls)
		}
	})

	t.Run("全量预量化与普通仓库判定不依赖defaultQuant", func(t *testing.T) {
		cases := []struct {
			repo  string
			quant string
			want  bool
		}{
			{"Qwen/Qwen3-32B-FP8", "bf16", true},
			{"nvidia/Llama-3.3-70B-Instruct-NVFP4", "bf16", true},
			{"Qwen/Qwen3-32B-AWQ", "", true},
			{"TheBloke/Llama-3-8B-GPTQ", "bf16", true},
			{"Intel/Qwen3-14B-int4-AutoRound", "bf16", true},
			{"unsloth/Llama-3-8B-bnb-4bit", "bf16", true},
			{"org/Model-Int8", "fp16", true},
			{"Qwen/Qwen3-32B-Instruct", "fp8", false},
			{"Qwen/Qwen3-32B-Instruct", "awq", false},
			{"Qwen/Qwen3-32B-Instruct", "int4", false},
			{"", "fp8", false},
		}
		for _, tc := range cases {
			if got := isPrequantizedRepo(tc.repo, tc.quant); got != tc.want {
				t.Errorf("isPrequantizedRepo(%q, %q) = %v，期望 %v", tc.repo, tc.quant, got, tc.want)
			}
		}
	})
}
