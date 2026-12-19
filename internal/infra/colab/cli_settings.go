package colab

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type cliSettingsStamp struct {
	modTime time.Time
	size    int64
}

var (
	cliUpdateDisabledCache      sync.Map // cleanHome -> cliSettingsStamp
	cliUpdateDisabledCacheCount atomic.Int64
)

const maxCLIUpdateDisabledCacheEntries = 512

func storeCLIUpdateDisabledStamp(cleanHome string, stamp cliSettingsStamp) {
	if _, exists := cliUpdateDisabledCache.Load(cleanHome); !exists {
		if cliUpdateDisabledCacheCount.Add(1) > maxCLIUpdateDisabledCacheEntries {
			cliUpdateDisabledCache.Range(func(k, _ any) bool {
				cliUpdateDisabledCache.Delete(k)
				return true
			})
			cliUpdateDisabledCacheCount.Store(1)
		}
	}
	cliUpdateDisabledCache.Store(cleanHome, stamp)
}

// EnsureCLIUpdateCheckDisabled 幂等关闭官方 Colab CLI 的同步更新与公告联网检测（pypi.org / raw.githubusercontent.com），
// 避免每 24 小时在主线程阻塞最多 5 秒或经本地代理桥触发非白名单 403；严格保留原 settings.json 中其余字段。
func EnsureCLIUpdateCheckDisabled(home string) error {
	cleanHome := filepath.Clean(home)
	if cleanHome == "" || cleanHome == "." {
		return nil
	}
	cfgDir := filepath.Join(cleanHome, ".config", "colab-cli")
	settingsPath := filepath.Join(cfgDir, "settings.json")

	if st, err := os.Stat(settingsPath); err == nil && st.Mode().IsRegular() {
		stamp := cliSettingsStamp{modTime: st.ModTime().UTC(), size: st.Size()}
		if prev, ok := cliUpdateDisabledCache.Load(cleanHome); ok && prev == stamp {
			return nil
		}
		if raw, rErr := os.ReadFile(settingsPath); rErr == nil {
			var doc map[string]any
			if json.Unmarshal(raw, &doc) == nil {
				if v, exists := doc["enable_update_check"]; exists {
					if b, isBool := v.(bool); isBool && !b {
						storeCLIUpdateDisabledStamp(cleanHome, stamp)
						return nil
					}
				}
			}
		}
	}

	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return err
	}
	lockPath := settingsPath + ".lock"
	lf, err := openCLILockFile(lockPath)
	if err != nil {
		return err
	}
	defer lf.Close()
	acquired := false
	for range 20 {
		ok, lErr := tryCLIFileLock(lf)
		if lErr != nil {
			return lErr
		}
		if ok {
			acquired = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !acquired {
		return nil
	}

	doc := make(map[string]any)
	if raw, rErr := os.ReadFile(settingsPath); rErr == nil && len(raw) > 0 {
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
			doc = parsed
		}
	}
	if v, exists := doc["enable_update_check"]; exists {
		if b, isBool := v.(bool); isBool && !b {
			if st, sErr := os.Stat(settingsPath); sErr == nil {
				storeCLIUpdateDisabledStamp(cleanHome, cliSettingsStamp{modTime: st.ModTime().UTC(), size: st.Size()})
			}
			return nil
		}
	}
	doc["enable_update_check"] = false
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')

	tmp, err := os.CreateTemp(cfgDir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := renameCLIFileAtomic(tmpName, settingsPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if st, sErr := os.Stat(settingsPath); sErr == nil {
		storeCLIUpdateDisabledStamp(cleanHome, cliSettingsStamp{modTime: st.ModTime().UTC(), size: st.Size()})
	}
	return nil
}
