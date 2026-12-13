package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
)

const panelReleasesURL = "https://github.com/yys9253462-gif/colab-fleet/releases"
const panelReleasesAPI = "https://api.github.com/repos/yys9253462-gif/colab-fleet/releases"
const panelCheckInterval = 6 * time.Hour
const panelCheckCooldown = 30 * time.Second

var panelCommitID = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

type PanelReleaseInfo struct {
	Tag         string `json:"tag"`
	Title       string `json:"title"`
	Notes       string `json:"notes" doc:"GitHub 发行说明原文，仅按文本显示"`
	PublishedAt string `json:"published_at"`
	URL         string `json:"url"`
}

type panelReleaseCache struct {
	CheckedAt time.Time          `json:"checked_at"`
	Releases  []PanelReleaseInfo `json:"releases"`
}

type panelUpdateChecker struct {
	mu            sync.Mutex
	installing    sync.Mutex
	current       string // 仅用于比较的正式版本号
	officialBuild bool
	client        *http.Client
	inspect       panelPlatformInspector
	enqueue       panelUpdateSubmitter
	cachePath     string
	cache         panelReleaseCache
	lastAttempt   time.Time
	lastError     error
	inFlight      chan struct{}
}

func newPanelUpdateChecker(version, build, dir string) *panelUpdateChecker {
	c := &panelUpdateChecker{inspect: inspectPanelUpdate, enqueue: enqueuePanelUpdate, client: &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if version != "" && build != "" && build != "dev" {
		c.current = canonicalPanelVersion(version)
		c.officialBuild = c.current != ""
		// 手动发布使用 版本号+Git提交号。只比较基础版本，不能据此允许自动安装。
		if base, commit, ok := strings.Cut(version, "+"); ok && panelCommitID.MatchString(commit) {
			c.current = canonicalPanelVersion(base)
		}
	}
	if dir != "" {
		c.cachePath = filepath.Join(dir, "github-release-cache.json")
		file, err := os.Open(c.cachePath)
		if err == nil {
			defer file.Close()
			var cached panelReleaseCache
			if json.NewDecoder(io.LimitReader(file, 2<<20)).Decode(&cached) == nil && !cached.CheckedAt.IsZero() && !cached.CheckedAt.After(time.Now()) && len(cached.Releases) > 0 && len(cached.Releases) <= 10 {
				valid := true
				for _, r := range cached.Releases {
					if !officialPanelTag(r.Tag) || r.URL != panelReleasesURL+"/tag/"+r.Tag {
						valid = false
						break
					}
				}
				if valid {
					c.cache = cached
				}
			}
		}
	}
	return c
}

func canonicalPanelVersion(v string) string {
	v = "v" + strings.TrimPrefix(v, "v")
	if officialPanelTag(v) {
		return v
	}
	return ""
}

func officialPanelTag(t string) bool {
	return len(t) <= 48 && semver.IsValid(t) && semver.Canonical(t) == t && semver.Prerelease(t) == ""
}

func comparePanelVersions(current, latest string) string {
	if !officialPanelTag(current) || !officialPanelTag(latest) {
		return "unknown"
	}
	switch semver.Compare(current, latest) {
	case -1:
		return "available"
	case 1:
		return "ahead"
	default:
		return "current"
	}
}

type githubPanelRelease struct {
	Tag         string `json:"tag_name"`
	Title       string `json:"name"`
	Notes       string `json:"body"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
}

func (r githubPanelRelease) info() (PanelReleaseInfo, bool) {
	if r.Draft || r.Prerelease || !officialPanelTag(r.Tag) {
		return PanelReleaseInfo{}, false
	}
	if _, err := time.Parse(time.RFC3339, r.PublishedAt); err != nil {
		return PanelReleaseInfo{}, false
	}
	title := strings.TrimSpace(r.Title)
	if title == "" {
		title = r.Tag
	}
	return PanelReleaseInfo{Tag: r.Tag, Title: title, Notes: r.Notes, PublishedAt: r.PublishedAt, URL: panelReleasesURL + "/tag/" + r.Tag}, true
}

func (c *panelUpdateChecker) fetch(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "colab-fleet-update-check")
	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("暂时无法连接 GitHub，请检查网络后重试")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusTooManyRequests:
		return errors.New("GitHub 暂时限制此地址的请求，请稍后重试")
	default:
		return fmt.Errorf("GitHub 发行信息暂不可用（HTTP %d）", resp.StatusCode)
	}
	// GitHub 列表还包含每个发行附件的元数据。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil || len(raw) > 4<<20 || json.Unmarshal(raw, out) != nil {
		return errors.New("GitHub 返回的发行信息不完整，请稍后重试")
	}
	return nil
}

func (c *panelUpdateChecker) fetchReleases(ctx context.Context) ([]PanelReleaseInfo, error) {
	var designated githubPanelRelease
	if err := c.fetch(ctx, panelReleasesAPI+"/latest", &designated); err != nil {
		return nil, err
	}
	latest, ok := designated.info()
	if !ok {
		return nil, errors.New("GitHub 尚未提供可识别的正式发行版本")
	}
	result := []PanelReleaseInfo{latest}
	if comparePanelVersions(c.current, latest.Tag) != "available" {
		return result, nil
	}
	var recent []githubPanelRelease
	if err := c.fetch(ctx, panelReleasesAPI+"?per_page=20", &recent); err != nil {
		return nil, err
	}
	seen := map[string]bool{latest.Tag: true}
	for _, r := range recent {
		info, ok := r.info()
		if !ok || seen[info.Tag] || semver.Compare(info.Tag, c.current) <= 0 || semver.Compare(info.Tag, latest.Tag) >= 0 {
			continue
		}
		seen[info.Tag] = true
		result = append(result, info)
	}
	sort.Slice(result, func(i, j int) bool { return semver.Compare(result[i].Tag, result[j].Tag) > 0 })
	return result[:min(10, len(result))], nil
}

// 仅在完整取得发行信息后替换缓存。
func (c *panelUpdateChecker) check(ctx context.Context, minAge time.Duration) error {
	c.mu.Lock()
	if done := c.inFlight; done != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
		c.mu.Lock()
		err := c.lastError
		c.mu.Unlock()
		return err
	}
	if !c.lastAttempt.IsZero() && time.Since(c.lastAttempt) < minAge {
		err := c.lastError
		c.mu.Unlock()
		return err
	}
	c.inFlight = make(chan struct{})
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		close(c.inFlight)
		c.inFlight = nil
		c.mu.Unlock()
	}()
	releases, err := c.fetchReleases(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastError = err
	c.lastAttempt = time.Now()
	if err != nil {
		return err
	}
	c.cache = panelReleaseCache{CheckedAt: c.lastAttempt.UTC(), Releases: releases}
	if c.cachePath != "" {
		if saveErr := saveReleaseCache(c.cachePath, c.cache); saveErr != nil {
			log.Printf("保存 GitHub 发行信息缓存失败：%v", saveErr)
		}
	}
	return nil
}

func saveReleaseCache(path string, cache panelReleaseCache) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".github-release-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(cache)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (c *panelUpdateChecker) run(ctx context.Context) {
	// 启动时先让面板就绪，再发起首个网络请求。
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		c.mu.Lock()
		next := time.Until(c.cache.CheckedAt.Add(panelCheckInterval))
		c.mu.Unlock()
		if next <= 0 {
			if err := c.check(ctx, panelCheckCooldown); err != nil {
				next = 15 * time.Minute
			} else {
				next = panelCheckInterval
			}
		}
		timer.Reset(next)
	}
}
