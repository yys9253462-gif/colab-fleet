package training

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func s62MakeWAV(sec, rate int) []byte {
	samples := sec * rate
	dataSize := samples * 2
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataSize))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(rate*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

// TestS62TrainingStartAsyncDoesNotBlockHTTP 验证 P1-2：
// StartTraining 改为异步后台启动，即使远端 train 命令长时间阻塞或 HTTP 请求上下文立刻取消，
// 接口也必须在毫秒级返回受理状态，且后台协程仍能基于服务根上下文完成启动并交由监控跟踪。
func TestS62TrainingStartAsyncDoesNotBlockHTTP(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var trainCalls atomic.Int32
	base := newV27NodeStub()
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py train ") {
				trainCalls.Add(1)
				close(entered)
				select {
				case <-release:
					return resultMark + `{"ok":true,"steps":200}` + "\n", "", 0, nil
				case <-ctx.Done():
					return "", "", -1, ctx.Err()
				}
			}
			if strings.Contains(cmd, "voice_train.py status ") {
				return resultMark + `{"ok":true,"state":"running","step":12,"total":200}` + "\n", "", 0, nil
			}
			return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
		},
	}
	svc, _, _, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusReview, "")

	reqCtx, cancelReq := context.WithCancel(t.Context())
	startAt := time.Now()
	doneCh := make(chan struct {
		job Job
		err error
	}, 1)
	go func() {
		j, err := svc.StartTraining(reqCtx, testClaimID, StartInput{Steps: 200, SaveServer: true})
		doneCh <- struct {
			job Job
			err error
		}{j, err}
	}()

	var res struct {
		job Job
		err error
	}
	select {
	case res = <-doneCh:
	case <-time.After(1 * time.Second):
		close(release)
		t.Fatal("StartTraining 仍同步阻塞在远端 train 命令上，未改为异步受理返回")
	}
	if res.err != nil {
		close(release)
		t.Fatalf("异步 StartTraining 受理失败：%v", res.err)
	}
	if res.job.Status != StatusTraining {
		close(release)
		t.Fatalf("异步 StartTraining 应立刻返回 training 受理态，实际 status=%s（耗时 %v）", res.job.Status, time.Since(startAt))
	}

	// 模拟反代超时或关闭网页导致 HTTP 请求上下文取消：不得中断后台启动协程。
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("后台启动协程未向远端下发 train 命令")
	}
	cancelReq()
	time.Sleep(30 * time.Millisecond)
	close(release)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := svc.Get(t.Context(), testClaimID)
		if err == nil && got.Status == StatusTraining && got.StartedAt != "" {
			if trainCalls.Load() != 1 {
				t.Fatalf("期望远端仅启动 1 次，实际 %d 次", trainCalls.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := svc.Get(t.Context(), testClaimID)
	t.Fatalf("HTTP 上下文取消后后台启动未完成确认：status=%s started_at=%q msg=%q err=%q", got.Status, got.StartedAt, got.Message, got.Error)
}

// TestS62TrainingRetryClearsCancelMarkersAndHandlesRemoteCancelled 验证 P1-1：
// 1. 远端启动命令在执行 voice_train.py train 前必须安全清理残留的 .train.cancel 与 stop_requested；
// 2. 启动期间若远端返回“该训练任务已取消”，控制面必须落为终态 cancelled 而非退回 review 死循环。
func TestS62TrainingRetryClearsCancelMarkersAndHandlesRemoteCancelled(t *testing.T) {
	t.Run("远端返回已取消回执时落为cancelled而非退回review", func(t *testing.T) {
		base := newV27NodeStub()
		var trainCmd string
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py train ") {
					trainCmd = cmd
					return resultMark + `{"ok":false,"error":"该训练任务已取消"}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusReview, "")

		if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{Steps: 200, SaveServer: true}); err != nil {
			t.Fatalf("StartTraining 受理失败：%v", err)
		}
		got := s53WaitStatus(svc, testClaimID, StatusCancelled, 3*time.Second)
		if got.Status != StatusCancelled || got.FinishedAt == "" {
			t.Fatalf("远端明确返回该训练任务已取消时应落为 cancelled 终态，实际 status=%s finished_at=%q msg=%q", got.Status, got.FinishedAt, got.Message)
		}
		if !strings.Contains(trainCmd, ".train.cancel") || !strings.Contains(trainCmd, "stop_requested") {
			t.Fatalf("train 启动前导脚本未包含残留 .train.cancel / stop_requested 清理逻辑")
		}
	})

	t.Run("Unix真实壳层验证启动前导清理残留取消屏障且不误伤活跃进程并拦截软链", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("仅在 Linux/WSL 环境执行真实 POSIX 壳层与软链权限核验")
		}
		tmpJob := filepath.Join(t.TempDir(), "job-clean")
		if err := os.MkdirAll(tmpJob, 0o700); err != nil {
			t.Fatal(err)
		}
		cancelFile := filepath.Join(tmpJob, ".train.cancel")
		stopFile := filepath.Join(tmpJob, "stop_requested")
		if err := os.WriteFile(cancelFile, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stopFile, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		snippet := strings.ReplaceAll(remoteTrainClearCancelPrelude(testClaimID), remoteJobDir(testClaimID), tmpJob)
		cmd := exec.Command("sh", "-c", snippet+"\necho DONE_OK")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "DONE_OK") {
			t.Fatalf("正常清理取消屏障失败: err=%v out=%q", err, string(out))
		}
		if _, err := os.Stat(cancelFile); !os.IsNotExist(err) {
			t.Fatalf(".train.cancel 未被清理: err=%v", err)
		}
		if _, err := os.Stat(stopFile); !os.IsNotExist(err) {
			t.Fatalf("stop_requested 未被清理: err=%v", err)
		}

		// 将 .train.cancel 替换为指向外部文件的符号链接：必须拦截并输出安全错误 JSON，不得继续执行后续命令或删除外部目标。
		outside := filepath.Join(t.TempDir(), "keep.txt")
		if err := os.WriteFile(outside, []byte("KEEP"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, cancelFile); err != nil {
			t.Fatal(err)
		}
		cmdLink := exec.Command("sh", "-c", snippet+"\necho SHOULD_NOT_REACH")
		outLink, err := cmdLink.CombinedOutput()
		if err != nil {
			t.Fatalf("软链安全拦截应以 exit 0 输出错误 JSON 供 runScript 解析，实际 err=%v out=%q", err, string(outLink))
		}
		if strings.Contains(string(outLink), "SHOULD_NOT_REACH") || !strings.Contains(string(outLink), "取消标记存在非法符号链接") {
			t.Fatalf("软链取消标记未被拦截：out=%q", string(outLink))
		}
		if raw, rErr := os.ReadFile(outside); rErr != nil || string(raw) != "KEEP" {
			t.Fatalf("软链外部目标被误动：raw=%q err=%v", string(raw), rErr)
		}
	})
}

// TestS62Qwen3TTSDeployLikeExcludesBaseModel 验证 R3P-P1-01：
// Qwen3-TTS-12Hz-1.7B-Base 仅支持克隆、不支持 LoRA 训练与试听，必须被训练域严格排除；
// CustomVoice 与 VoiceDesign 变体必须正常放行。
func TestS62Qwen3TTSDeployLikeExcludesBaseModel(t *testing.T) {
	ctx := t.Context()
	audioB64 := base64.StdEncoding.EncodeToString(s62MakeWAV(62, 16000))

	t.Run("仅部署Base模型时Create与StartTraining均必须拒绝", func(t *testing.T) {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		if _, err := store.SQL.ExecContext(ctx,
			`UPDATE recipe_deployments SET model_name = 'Qwen/Qwen3-TTS-12Hz-1.7B-Base', recipe_name = 'Qwen3-TTS 1.7B Base' WHERE node_id = 'node-v27'`); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Create(ctx, CreateInput{
			Name:     "误命中Base测试",
			Model:    "qwen3tts",
			NodeID:   "node-v27",
			AudioB64: audioB64,
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("仅部署 Qwen3-TTS-12Hz-1.7B-Base 时 Create 必须返回 ErrInvalid 拒绝，实际 err=%v", err)
		}

		// 即使已有历史 qwen3tts review 草稿，StartTraining 事务内同样必须拒认 Base 部署。
		seedClaim(t, svc, StatusReview, "")
		if _, err := store.SQL.ExecContext(ctx, `UPDATE training_jobs SET model = 'qwen3tts' WHERE id = ?`, testClaimID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.StartTraining(ctx, testClaimID, StartInput{Steps: 3, SaveServer: true}); !errors.Is(err, ErrConflict) {
			t.Fatalf("节点仅部署 Base 模型时 StartTraining 必须返回 ErrConflict 拦截，实际 err=%v", err)
		}
	})

	for _, okModel := range []string{
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
		"Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign",
	} {
		t.Run("合法变体放行_"+okModel, func(t *testing.T) {
			svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
			if _, err := store.SQL.ExecContext(ctx,
				`UPDATE recipe_deployments SET model_name = ?, recipe_name = ? WHERE node_id = 'node-v27'`, okModel, okModel); err != nil {
				t.Fatal(err)
			}
			j, err := svc.Create(ctx, CreateInput{
				Name:     "合法Qwen音色",
				Model:    "qwen3tts",
				NodeID:   "node-v27",
				AudioB64: audioB64,
			})
			if err != nil {
				t.Fatalf("合法变体 %s 创建 qwen3tts 训练失败：%v", okModel, err)
			}
			waitJobStatus(t, svc, j.ID, StatusReview)
		})
	}
}

// TestS62TrainDirRepoSafetyAndHomeAncestorSymlink 验证 R2-P1-1 与 R2-P2-4：
// 1. /content/nexus_train、bin、任务目录与 ensure_repo 源码目录必须补齐非软链、属主与禁组/他写权限校验；
// 2. remoteVoiceCacheCleanupSnippet 必须与 Python 端一致校验 $HOME 全祖先路径不含软链；
// 3. 识别环境安装脚本必须使用 && 而非 ; 连接 uv venv 与 uv pip install。
func TestS62TrainDirRepoSafetyAndHomeAncestorSymlink(t *testing.T) {
	base := newV27NodeStub()
	var capturedTrainCmd, capturedPrepCmd string
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py train ") {
				capturedTrainCmd = cmd
			}
			if strings.Contains(cmd, "voice_train.py prep ") {
				capturedPrepCmd = cmd
			}
			return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
		},
	}
	svc, _, _, _ := setupV27TrainingFixture(t, node)
	_, err := svc.runScript(t.Context(), "node-v27", "train", testClaimID, Models["voxcpm2"], map[string]any{"model": "voxcpm2", "steps": 200}, time.Minute)
	if err != nil {
		t.Fatalf("runScript(train) 失败：%v", err)
	}
	_, err = svc.runScript(t.Context(), "node-v27", "prep", testClaimID, Models["voxcpm2"], map[string]any{"language": "zh"}, time.Minute)
	if err != nil {
		t.Fatalf("runScript(prep) 失败：%v", err)
	}

	// 1. 核验 /content/nexus_train 与 _voxcpm_src 的非软链、属主、禁他写校验。
	for _, needle := range []string{"-L", "-O", "_voxcpm_src"} {
		if !strings.Contains(capturedTrainCmd, needle) {
			t.Errorf("train 脚本缺少目录与仓库安全校验关键字 %q", needle)
		}
	}
	// 2. 核验 ASR 环境安装不再使用分号 ; 连接 uv venv 与 uv pip install。
	if strings.Contains(capturedPrepCmd, `uv venv -q --python 3.11 "$E" >/dev/null 2>&1; uv pip install`) {
		t.Errorf("prep 识别环境安装仍使用分号 ; 吞掉 uv venv 失败原因")
	}
	if !strings.Contains(capturedPrepCmd, "&& uv pip install") {
		t.Errorf("prep 识别环境安装应使用 && 连接 uv venv 与 uv pip install")
	}

	// 3. 在 Linux/WSL 下实测 $HOME 祖先目录为软链时，Go 清理脚本与 Python 端统一回退 /tmp/colab-nexus-voice-loras-<uid>。
	if runtime.GOOS != "windows" {
		tmp := t.TempDir()
		realHomeRoot := filepath.Join(tmp, "data_home")
		realUserHome := filepath.Join(realHomeRoot, "alice")
		if err := os.MkdirAll(filepath.Join(realUserHome, ".cache", "colab-nexus", "voice_loras", "voice-aabbccddeeff"), 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkHomeParent := filepath.Join(tmp, "home")
		if err := os.Symlink(realHomeRoot, symlinkHomeParent); err != nil {
			t.Fatal(err)
		}
		fakeHome := filepath.Join(symlinkHomeParent, "alice")
		snippet := remoteVoiceCacheCleanupSnippet("voice-aabbccddeeff") + "\n_cleanup_tmp_voice_cache\n"
		cmd := exec.Command("bash", "-c", snippet)
		cmd.Env = append(os.Environ(), "HOME="+fakeHome)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("执行清理片段失败：%v out=%s", runErr, string(out))
		}
		// 因为 $HOME 祖先 /home 是软链，Go 清理逻辑必须与 Python 对齐回退 /tmp，不得误删真实 $HOME 下的目录。
		if _, statErr := os.Stat(filepath.Join(realUserHome, ".cache", "colab-nexus", "voice_loras", "voice-aabbccddeeff")); os.IsNotExist(statErr) {
			t.Fatal("$HOME 祖先目录为软链时，Go 清理脚本未与 Python 对齐回退 /tmp，误删了 $HOME 路径下缓存")
		}
	}
}

// TestS62TrainingErrorSanitizationAndDownloadAuth500 验证 P2-1、P2-2 与 P2-5：
// 1. mapErr 对内部数据库/路径错误脱敏并屏蔽底层细节；
// 2. export.go 对 drive_error 与 finishArchive 的 lastErr 落库脱敏；
// 3. MountDownloads 遇会话校验数据库故障返回 HTTP 500 而非误返 401 踢出管理员；
// 4. 权重下载与试听读取拒绝符号链接（Unix O_NOFOLLOW）。
func TestS62TrainingErrorSanitizationAndDownloadAuth500(t *testing.T) {
	ctx := t.Context()

	t.Run("mapErr屏蔽数据库SQL与本机路径并脱敏凭据", func(t *testing.T) {
		rawErr := errors.New(`已删除记录，清理本地录音失败: remove C:\secret\admin\db.sqlite: sql: database is locked bearer sk-nexus-FAKE-SECRET-9999`)
		mapped := mapErr(rawErr)
		var em *huma.ErrorModel
		if !errors.As(mapped, &em) {
			t.Fatalf("mapErr 应返回 *huma.ErrorModel，实际 %T", mapped)
		}
		body := em.Detail + " " + em.Title
		for _, forbidden := range []string{"sql:", "database is locked", `C:\secret`, "sk-nexus-FAKE-SECRET-9999"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("mapErr 泄露了内部错误或敏感凭据 %q：%s", forbidden, body)
			}
		}
	})

	t.Run("MountDownloads会话校验数据库故障返500而非401", func(t *testing.T) {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		authSvc := auth.NewService(store, 24)
		token, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-S62-0001")
		if err != nil {
			t.Fatal(err)
		}
		router := chi.NewRouter()
		MountDownloads(router, svc, authSvc)

		// 破坏会话表以模拟底层数据库故障。
		if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE admin_sessions RENAME TO admin_sessions_broken_s62`); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/training/jobs/train-000000000001/lora", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("权重下载会话校验数据库故障应返 HTTP 500，严禁误返 401 踢出管理员，实际 HTTP %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("drive_error与finishArchive落库前脱敏", func(t *testing.T) {
		node := newV27NodeStub()
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-62e1e2e3e4e5"
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '云盘脱敏测试', 'node-v27', 'saving', 1, 1, 'A', 'tok-s62', ?, ?, ?)`,
			jobID, now, now, now); err != nil {
			t.Fatal(err)
		}
		lease := ownerLease{owner: "A", token: "tok-s62"}
		node.weightData = []byte("LORA")
		node.configData = []byte("{}")
		node.onExport = func(context.Context) (string, error) {
			return resultMark + `{"ok":true,"model":"voxcpm2","files":{"lora_weights.safetensors":{"size":4},"lora_config.json":{"size":2}},"drive_error":"Authorization: Bearer sk-nexus-FAKE-DRIVE-SECRET-1234"}` + "\n", nil
		}
		j, err := svc.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		svc.save(lease.bind(ctx), j)
		after, err := svc.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != StatusDone {
			t.Fatalf("期望 save_server=1 归档完成为 done，实际 status=%s err=%q", after.Status, after.Error)
		}
		if strings.Contains(after.Message, "sk-nexus-FAKE-DRIVE-SECRET-1234") {
			t.Fatalf("drive_error 落库前未脱敏：%q", after.Message)
		}
	})

	t.Run("权重下载与试听读取拒绝符号链接", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows 非提权环境跳过符号链接测试，将在 WSL Linux 验证")
		}
		svc, gw, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		jobID := "train-62f1f2f3f4f5"
		voiceID := "voice-62f1f2f3f4f5"
		now := core.UTCNowISO()
		secretFile := filepath.Join(t.TempDir(), "outside.secret")
		if err := os.WriteFile(secretFile, []byte("OUTSIDE-SECRET-DATA"), 0o600); err != nil {
			t.Fatal(err)
		}
		vdir := gw.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(vdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, filepath.Join(vdir, "lora_weights.safetensors")); err != nil {
			t.Fatal(err)
		}
		jdir := svc.jobDir(jobID)
		if err := os.MkdirAll(jdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, filepath.Join(jdir, "sample.wav")); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, voice_id, lora_bytes, sample_available, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '软链测试', 'node-v27', 'done', 1, ?, 19, TRUE, ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}
		if dl, err := svc.openWeightDownload(ctx, jobID); err == nil {
			_ = dl.file.Close()
			t.Fatal("openWeightDownload 跟随了符号链接权重文件")
		}
		if _, err := svc.Sample(ctx, jobID); err == nil {
			t.Fatal("Sample 跟随了符号链接试听文件")
		}
	})

	t.Run("Huma接口返回脱敏错误不透出SQL明细", func(t *testing.T) {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		authSvc := auth.NewService(store, 24)
		token, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-S62-0002")
		if err != nil {
			t.Fatal(err)
		}
		r := chi.NewRouter()
		api := humachi.New(r, huma.DefaultConfig("S62", "test"))
		RegisterRoutes(api, svc, authSvc)

		if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE training_jobs RENAME TO training_jobs_broken_s62`); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/training/jobs/train-000000000001", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("数据库表损坏查询任务应返 500 而非 %d，body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(strings.ToLower(rec.Body.String()), "no such table") || strings.Contains(strings.ToLower(rec.Body.String()), "sqlite") {
			t.Fatalf("HTTP 接口向前端透出了底层数据库错误：%s", rec.Body.String())
		}
	})
}

// TestS62CancelOnlineSavingJobStopsExportStage 验证 P2-3：
// 节点在线且归档尚未登记完成时，管理员可安全取消卡住的 saving 导出任务并释放节点占用。
func TestS62CancelOnlineSavingJobStopsExportStage(t *testing.T) {
	ctx := t.Context()
	entered := make(chan struct{})
	var stopStageCalled atomic.Bool
	base := newV27NodeStub()
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(execCtx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py stage ") && strings.Contains(cmd, `"stage":"export"`) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				<-execCtx.Done()
				return "", "", -1, execCtx.Err()
			}
			if strings.Contains(cmd, "voice_train.py cancel ") && strings.Contains(cmd, `"stage":"export"`) {
				stopStageCalled.Store(true)
				return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
			}
			return base.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
		},
	}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	now := core.UTCNowISO()
	jobID := "train-62a1b2c3d4e5"
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
		(id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
		VALUES (?, 'voice', 'voxcpm2', 'zh', '在线取消导出', 'node-v27', 'saving', 1, 0, ?, ?)`,
		jobID, now, now); err != nil {
		t.Fatal(err)
	}
	svc.Start(ctx)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("归档任务未进入远端 export 阶段")
	}
	if err := svc.Cancel(ctx, jobID); err != nil {
		t.Fatalf("在线节点未完成登记的归档任务应允许安全取消，实际返回：%v", err)
	}
	if !stopStageCalled.Load() {
		t.Fatal("取消在线归档任务未向远端下发 export 阶段停止确认")
	}
	got := s53WaitStatus(svc, jobID, StatusCancelled, 2*time.Second)
	if got.Status != StatusCancelled {
		t.Fatalf("取消后任务应落为 cancelled，实际 %s", got.Status)
	}
	if busy, err := svc.HasActiveTrainingOnNode(ctx, "node-v27"); err != nil || busy {
		t.Fatalf("取消在线归档后节点仍被占用：busy=%v err=%v", busy, err)
	}
}
