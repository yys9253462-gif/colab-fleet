package runtimes

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var modelMetadataName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*(?:/[a-zA-Z0-9_][a-zA-Z0-9._-]*)?$`)

// RenderLaunchPortGuard 先清空旧端口，再发布只供跨控制台识别的模型信息。
// 非标准仓库名（如私有绝对路径）仍可由原适配器启动，但不应通过清单对外展示。
func RenderLaunchPortGuard(port int, modelID string, started time.Time) (string, error) {
	cleanup, err := RenderPortCleanup(port)
	if err != nil {
		return "", err
	}
	if len(modelID) > 256 || !modelMetadataName.MatchString(modelID) {
		return cleanup, nil
	}
	for _, part := range strings.Split(strings.ToLower(modelID), "/") {
		if strings.HasPrefix(part, "hf_") || strings.HasPrefix(part, "sk-") || strings.HasPrefix(part, "ghp_") || strings.HasPrefix(part, "github_pat_") {
			return cleanup, nil
		}
	}
	data := struct {
		Model   string `json:"model"`
		Started string `json:"runtime_started_at,omitempty"`
	}{Model: modelID}
	if !started.IsZero() && started.Unix() > 0 && !started.After(time.Now()) {
		data.Started = started.UTC().Format(time.RFC3339)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	publisher := strings.NewReplacer("{{PORT}}", strconv.Itoa(port), "{{MODEL_JSON}}", string(raw)).Replace(mustReadAsset("model_metadata.sh"))
	return cleanup + publisher + "\n", nil
}

// RenderPortGuardAfterPrelude 仅拼接在已加载 run_dir.sh 的启动器中。
// 保留端口清理前的逐级目录复核，省去重复定义和重新注入 HOME 初始化。
func RenderPortGuardAfterPrelude(port int, modelID string, started time.Time) (string, error) {
	guard, err := RenderLaunchPortGuard(port, modelID, started)
	if err != nil {
		return "", err
	}
	runPath := mustReadAsset("run_path.sh")
	if strings.Contains(guard, runPath) {
		return strings.Replace(guard, runPath, "", 1), nil
	}
	trimmed := strings.TrimSpace(runPath)
	if trimmed != "" && strings.Contains(guard, trimmed) {
		return strings.Replace(guard, trimmed, "", 1), nil
	}
	return guard, nil
}
