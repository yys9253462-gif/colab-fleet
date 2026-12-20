package colab

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

//go:embed observe_runtime.py
var observeRuntimeScript string

type RemoteRuntimeInfo struct {
	Models      []string
	Slugs       []string
	StartedAt   time.Time
	EstimatedAt time.Time
}

var invalidObservation = errors.New("云端实例暂未返回可核实的模型和开卡时间")
var safeObservedModel = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*(?:/[a-zA-Z0-9_][a-zA-Z0-9._-]*)?$`)

func siblingPython(bin string) string {
	dir := filepath.Dir(bin)
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, "python.exe")
	}
	first := filepath.Join(dir, "python")
	if info, err := os.Stat(first); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
		return first
	}
	return filepath.Join(dir, "python3")
}

func (p *CLIProfile) ObserveRuntime(ctx context.Context, endpoint string) (RemoteRuntimeInfo, error) {
	if !cliEndpointValue.MatchString(endpoint) {
		return RemoteRuntimeInfo{}, invalidObservation
	}
	bin, err := filepath.EvalSymlinks(p.bin)
	if err != nil {
		return RemoteRuntimeInfo{}, invalidObservation
	}
	check, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()
	unlock, err := p.lock(check)
	if err != nil {
		return RemoteRuntimeInfo{}, err
	}
	defer unlock()
	cmd := p.profileCommand(check, siblingPython(bin), []string{"-I", "-B", "-", endpoint}, nil)
	if cmd.Err != nil {
		cmd.closeBridge()
		return RemoteRuntimeInfo{}, cmd.Err
	}
	cmd.Stdin = strings.NewReader(observeRuntimeScript)
	var out cliOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.overflow {
		if check.Err() != nil {
			return RemoteRuntimeInfo{}, check.Err()
		}
		if err != nil && cmd.bridge != nil {
			if dialErr := cmd.bridge.LastDialError(); dialErr != nil {
				return RemoteRuntimeInfo{}, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
			}
		}
		return RemoteRuntimeInfo{}, invalidObservation
	}
	return parseObservation(out.String())
}

func parseObservation(raw string) (RemoteRuntimeInfo, error) {
	var v struct {
		Models, Slugs      []string
		Started, Estimated string
	}
	if json.Unmarshal([]byte(raw), &v) != nil || v.Models == nil || v.Slugs == nil || len(v.Models)+len(v.Slugs) > 16 {
		return RemoteRuntimeInfo{}, invalidObservation
	}
	for _, values := range [][]string{v.Models, v.Slugs} {
		for _, name := range values {
			if len(name) > 256 || !safeObservedModel.MatchString(name) {
				return RemoteRuntimeInfo{}, invalidObservation
			}
			for part := range strings.SplitSeq(strings.ToLower(name), "/") {
				if strings.HasPrefix(part, "sk-") || strings.HasPrefix(part, "hf_") || strings.HasPrefix(part, "ghp_") || strings.HasPrefix(part, "github_pat_") {
					return RemoteRuntimeInfo{}, invalidObservation
				}
			}
		}
	}
	start, _ := time.Parse(time.RFC3339, v.Started)
	estimate, _ := time.Parse(time.RFC3339, v.Estimated)
	return RemoteRuntimeInfo{Models: v.Models, Slugs: v.Slugs, StartedAt: start, EstimatedAt: estimate}, nil
}
