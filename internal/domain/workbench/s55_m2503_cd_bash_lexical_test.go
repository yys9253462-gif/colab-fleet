// 本文件为 S55-P2-62（M25-03）交互终端纯 cd 词法解析对齐真实 GNU Bash 语义（双引号反斜杠、含引号波浪号、短横线参数）回归测试。
package workbench

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestS55M2503PureCDBashLexicalParity(t *testing.T) {
	// 1. 双引号内仅 $、`、"、\ 具备转义含义，\/ 等其他反斜杠必须保留为字面字符，绝不误判为绝对路径跳过守卫。
	t.Run("双引号内反斜杠仅转义特定四字符", func(t *testing.T) {
		toks := tokenizePureCDArgs(`cd "\/tmp"`)
		if len(toks) != 1 || toks[0].val != `\/tmp` {
			t.Fatalf(`cd "\/tmp" 词法值应保留字面 \/tmp，实际=%+v`, toks)
		}
		if got := buildPureCDExecCommand(`cd "\/tmp"`, "/content/deleted", ""); !strings.Contains(got, cwdGuardSuffix) {
			t.Fatalf(`cd "\/tmp" 属相对路径，必须带 cwdGuardSuffix 保护，实际=%q`, got)
		}

		toks2 := tokenizePureCDArgs(`cd "\\/tmp"`)
		if len(toks2) != 1 || toks2[0].val != `\/tmp` {
			t.Fatalf(`cd "\\/tmp" 双反斜杠应转义为单反斜杠字面 \/tmp，实际=%+v`, toks2)
		}
		if got := buildPureCDExecCommand(`cd "\\/tmp"`, "/content/deleted", ""); !strings.Contains(got, cwdGuardSuffix) {
			t.Fatalf(`cd "\\/tmp" 属相对路径，必须带 cwdGuardSuffix 保护，实际=%q`, got)
		}

		toksAbs := tokenizePureCDArgs(`cd "/tmp/a\"b\$c"`)
		if len(toksAbs) != 1 || toksAbs[0].val != `/tmp/a"b$c` {
			t.Fatalf(`双引号内 \" 与 \$ 应正确转义，实际=%+v`, toksAbs)
		}
		if got := buildPureCDExecCommand(`cd "/tmp/a\"b"`, "/content/deleted", ""); strings.Contains(got, cwdGuardSuffix) {
			t.Fatalf(`合法绝对路径 cd "/tmp/a\"b" 不应依赖旧目录守卫，实际=%q`, got)
		}
	})

	// 2. 波浪号前缀（首个 '/' 之前）任意字符被引用或转义时，Bash 禁止波浪号展开，必须按相对路径加守卫。
	t.Run("波浪号前缀含任意引号或转义均禁止展开", func(t *testing.T) {
		for _, relCmd := range []string{
			`cd ~"sub"`,
			`cd ~\sub`,
			`cd ~""`,
			`cd ~''`,
			`cd "~"/sub`,
			`cd \~/sub`,
			`cd ~root"x"`,
		} {
			got := buildPureCDExecCommand(relCmd, "/content/deleted", "")
			if !strings.Contains(got, cwdGuardSuffix) {
				t.Fatalf("命令 %q 波浪号前缀含引号或转义禁止展开，必须走 cwdGuardSuffix 保护，实际=%q", relCmd, got)
			}
		}

		// 反向确认：首个 '/' 之前完全未引用的波浪号（含斜杠后才出现引号）属合法家目录展开，可免守卫脱困。
		for _, homeCmd := range []string{
			`cd ~`,
			`cd ~/sub`,
			`cd ~/"my dir"`,
			`cd ~/'a b'`,
		} {
			got := buildPureCDExecCommand(homeCmd, "/content/deleted", "")
			if strings.Contains(got, cwdGuardSuffix) {
				t.Fatalf("合法家目录展开命令 %q 不应加 cwdGuardSuffix，实际=%q", homeCmd, got)
			}
		}
	})

	// 3. 短横线参数：cd -- - 改写为 cd -- ./- 进入字面 '-' 目录；cd "-" / cd '-' 与 cd - 对齐会话 prevCwd。
	t.Run("短横线参数对齐字面目录与会话上一目录语义", func(t *testing.T) {
		gotLiteral := buildPureCDExecCommand("cd -- -", "/content/work", "/tmp")
		if !strings.Contains(gotLiteral, cwdGuardSuffix) || !strings.Contains(gotLiteral, "cd -- ./-") {
			t.Fatalf("cd -- - 必须带 cwdGuardSuffix 并改写为 cd -- ./- 防 OLDPWD 劫持，实际=%q", gotLiteral)
		}
		gotLiteralFlag := buildPureCDExecCommand("cd -P -- -", "/content/work", "/tmp")
		if !strings.Contains(gotLiteralFlag, cwdGuardSuffix) || !strings.Contains(gotLiteralFlag, "cd -P -- ./-") {
			t.Fatalf("cd -P -- - 必须保留选项并改写为 cd -P -- ./-，实际=%q", gotLiteralFlag)
		}

		for _, prevCmd := range []string{`cd "-"`, `cd '-'`, `cd \-`, `cd -P "-"`} {
			execCode, localErr := preparePureCDExec(prevCmd, "/content/work", "/tmp")
			if localErr != "" || !strings.Contains(execCode, "'/tmp'") || strings.Contains(execCode, cwdGuardSuffix) {
				t.Fatalf("命令 %q 有 prevCwd 时应切回会话 prevCwd，实际 execCode=%q localErr=%q", prevCmd, execCode, localErr)
			}
			execEmpty, errEmpty := preparePureCDExec(prevCmd, "/content/work", "")
			if errEmpty == "" || execEmpty != "" {
				t.Fatalf("命令 %q 无 prevCwd 时应直接返回本地报错，实际 execCode=%q localErr=%q", prevCmd, execEmpty, errEmpty)
			}
		}
	})

	// 4. Linux/WSL 真实 GNU Bash 端到端验证：无状态子进程存在启动目录 OLDPWD 时，各边界均精确符合预期。
	if runtime.GOOS != "windows" {
		if bashBin, err := exec.LookPath("bash"); err == nil {
			t.Run("真GNU_Bash端到端验证", func(t *testing.T) {
				base := t.TempDir()
				startDir := filepath.Join(base, "start")
				dirA := filepath.Join(base, "a")
				dirADash := filepath.Join(dirA, "-")
				dirB := filepath.Join(base, "b")
				for _, d := range []string{startDir, dirADash, dirB} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				runInStart := func(script string) (int, string, string) {
					cmd := exec.Command(bashBin, "-c", script)
					cmd.Dir = startDir
					var so, se bytes.Buffer
					cmd.Stdout = &so
					cmd.Stderr = &se
					err := cmd.Run()
					code := 0
					if err != nil {
						if ee, ok := err.(*exec.ExitError); ok {
							code = ee.ExitCode()
						} else {
							t.Fatalf("执行真 bash 失败：%v", err)
						}
					}
					return code, strings.TrimSpace(so.String()), strings.TrimSpace(se.String())
				}

				// 4.1 cd -- - 必须真正进入 dirA/-，绝不能被前置 cd dirA 产生的 OLDPWD=startDir 劫持回 startDir。
				code, stdout, stderr := runInStart(buildPureCDExecCommand("cd -- -", dirA, dirB))
				if code != 0 || stdout != dirADash {
					t.Fatalf("真 bash 执行 cd -- - 期望进入 %q，实际 code=%d stdout=%q stderr=%q", dirADash, code, stdout, stderr)
				}

				// 4.2 cd "-" 必须切回会话 prevCwd（dirB），绝不能切回子进程启动目录 startDir。
				code, stdout, stderr = runInStart(buildPureCDExecCommand(`cd "-"`, dirA, dirB))
				if code != 0 || stdout != dirB {
					t.Fatalf(`真 bash 执行 cd "-" 期望切回会话 prevCwd=%q，实际 code=%d stdout=%q stderr=%q`, dirB, code, stdout, stderr)
				}

				// 4.3 删除 dirA 后，cd "\/tmp"、cd ~"sub"、cd ~\sub 全部被 cwdGuardSuffix 拦截报错，绝不越权切出。
				if err := os.RemoveAll(dirA); err != nil {
					t.Fatal(err)
				}
				for _, guardedCmd := range []string{`cd "\/tmp"`, `cd ~"sub"`, `cd ~\sub`, `cd -- -`} {
					code, stdout, stderr = runInStart(buildPureCDExecCommand(guardedCmd, dirA, dirB))
					if code == 0 || !strings.Contains(stderr, "当前工作目录已不存在") {
						t.Fatalf("真 bash 在已删目录执行 %q 必须被守卫拒绝，实际 code=%d stdout=%q stderr=%q", guardedCmd, code, stdout, stderr)
					}
				}
			})
		}
	}
}
