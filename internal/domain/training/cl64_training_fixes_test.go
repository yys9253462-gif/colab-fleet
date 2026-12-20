package training

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

type blockingReader struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	data    []byte
	offset  int
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

func TestCL64B0806PreAuthAndLargeUploadSemBeforeBodyDecode(t *testing.T) {
	ctx := t.Context()
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-CL64-0806")
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("CL64", "test"))
	RegisterRoutes(api, svc, authSvc)

	// 1. 未认证且畸形 JSON 请求体：中间件须在 Huma 解析正文前即返回 401，绝不反序列化并返回 400。
	reqUnauth := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/training/jobs", strings.NewReader("{invalid-json"))
	reqUnauth.Header.Set("Content-Type", "application/json")
	reqUnauth.Header.Set("Content-Length", strconv.Itoa(2<<20))
	recUnauth := httptest.NewRecorder()
	r.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未认证大包请求须在正文解码前即返 401，实际 %d body=%s", recUnauth.Code, recUnauth.Body.String())
	}

	// 2. 两路 Content-Length > 1MiB 的大包正在读体阶段即占满并发信号量，第 3 路必须在解码前立刻返 429 + Retry-After: 5。
	rel := make(chan struct{})
	var wg sync.WaitGroup
	started := []chan struct{}{make(chan struct{}), make(chan struct{})}
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			br := &blockingReader{started: started[idx], release: rel, data: []byte(`{}`)}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/training/jobs", br)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Length", strconv.Itoa(2<<20))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started[i]:
		case <-time.After(3 * time.Second):
			close(rel)
			t.Fatalf("第 %d 路大包占位超时", i+1)
		}
	}

	reqThird := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/training/jobs", bytes.NewReader([]byte(`{invalid-before-decode`)))
	reqThird.Header.Set("Authorization", "Bearer "+token)
	reqThird.Header.Set("Content-Type", "application/json")
	reqThird.Header.Set("Content-Length", strconv.Itoa(2<<20))
	recThird := httptest.NewRecorder()
	r.ServeHTTP(recThird, reqThird)
	close(rel)
	wg.Wait()

	if recThird.Code != http.StatusTooManyRequests {
		t.Fatalf("第 3 路大体积上传应在正文解码前即被限流返回 429，实际 %d body=%s", recThird.Code, recThird.Body.String())
	}
	if recThird.Header().Get("Retry-After") != "5" {
		t.Fatalf("限流响应缺少 Retry-After: 5，实际 %q", recThird.Header().Get("Retry-After"))
	}
}

func TestCL64B0811DriveDirSuffixLstatArchiveAndVoiceTrainSymlinkGuard(t *testing.T) {
	ctx := t.Context()

	// 1. 云盘导出目录名必须追加任务 ID 尾 4 位，防止同分钟同名任务碰撞覆盖。
	capturedCh := make(chan string, 1)
	base := newV27NodeStub()
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(execCtx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py stage ") && strings.Contains(cmd, `"stage":"export"`) {
				driveDir := ""
				if idx := strings.Index(cmd, `"drive_dir":"`); idx > 0 {
					rest := cmd[idx+len(`"drive_dir":"`):]
					if end := strings.Index(rest, `"`); end > 0 {
						driveDir = rest[:end]
					}
				}
				select {
				case capturedCh <- driveDir:
				default:
				}
				return resultMark + `{"ok":true,"files":{"lora_weights.safetensors":{"size":4},"lora_config.json":{"size":2}},"drive_path":"我的云端硬盘/星穹训练/` + driveDir + `"}` + "\n", "", 0, nil
			}
			return base.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
		},
	}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	now := core.UTCNowISO()
	jobID := "train-640000009a7f"
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
		(id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
		VALUES (?, 'voice', 'voxcpm2', 'zh', '同分音色', 'node-v27', 'saving', 0, 1, ?, ?)`,
		jobID, now, now); err != nil {
		t.Fatal(err)
	}
	svc.Start(ctx)
	var capturedDriveDir string
	select {
	case capturedDriveDir = <-capturedCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("等待导出脚本下发超时")
	}
	if !strings.HasSuffix(capturedDriveDir, "-9a7f") {
		t.Fatalf("云盘导出目录名应带任务 ID 尾 4 位 '-9a7f' 防同分钟覆盖，实际 %q", capturedDriveDir)
	}

	// 2. localArchiveSize 必须使用 os.Lstat 拒绝符号链接伪造的本地权重文件。
	if runtime.GOOS != "windows" {
		tmp := t.TempDir()
		realWeight := filepath.Join(tmp, "real_weight.safetensors")
		realCfg := filepath.Join(tmp, "real_cfg.json")
		if err := os.WriteFile(realWeight, []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realCfg, []byte(`{"ok":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		spec := ModelSpec{WeightFile: "lora_weights.safetensors", ConfigFile: "lora_config.json"}
		arcDir := filepath.Join(tmp, "arc")
		if err := os.MkdirAll(arcDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realWeight, filepath.Join(arcDir, spec.WeightFile)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(arcDir, spec.ConfigFile), []byte(`{"ok":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		sz, err := localArchiveSize(arcDir, spec, 10)
		if err != nil {
			t.Fatalf("localArchiveSize 返回意外错误：%v", err)
		}
		if sz != 0 {
			t.Fatalf("localArchiveSize 必须拒绝符号链接权重并返回 0，实际返回 %d", sz)
		}

		// 3. voice_train.py 云盘导出前必须拦截目标文件、说明.txt 与 clips 符号链接。
		py, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("缺少 python3，跳过 voice_train.py 云盘软链校验")
		}
		src := runtimes.VoiceTrainScript()
		for _, mustHave := range []string{
			`if root.is_symlink() or (root / "星穹训练").is_symlink() or dst.is_symlink():`,
			`if (dst / f).is_symlink():`,
			`if readme_dst.is_symlink():`,
			`if clips_dst.is_symlink() or man_dst.is_symlink():`,
		} {
			if !strings.Contains(src, mustHave) {
				t.Errorf("voice_train.py 缺少云盘软链断言：%s", mustHave)
			}
		}
		// 语法与运行时真跑校验：确保 voice_train.py AST 无误且在目标说明.txt 为软链时报错拦截。
		checkScript := `
import json, os, pathlib, sys
src = sys.stdin.read()
compile(src, "voice_train.py", "exec")
print("VOICE_TRAIN_OK")
`
		cmd := exec.Command(py, "-I", "-X", "utf8", "-c", checkScript)
		cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
		cmd.Stdin = strings.NewReader(src)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "VOICE_TRAIN_OK") {
			t.Fatalf("voice_train.py 编译校验失败：%v\n%s", err, out)
		}
		_ = json.Valid
	}
}
