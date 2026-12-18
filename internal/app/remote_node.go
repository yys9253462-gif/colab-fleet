package app

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 网页授权账号只在只读观测中使用受管 ADC。分配和释放仍沿用原先的运行时 API。
func (b *colabRuntimeBridge) observationCLI(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	profile, err := b.accountCLI(ctx, accountID)
	if err != nil || profile != nil || b.accounts == nil || accountID == "" {
		return profile, err
	}
	dir, err := b.accounts.ManagedCLIProfile(ctx, accountID)
	if err != nil || dir == "" {
		return nil, err
	}
	profile, err = colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
	if err != nil {
		return nil, err
	}
	if !profile.UsesWebADC() {
		return nil, errors.New("受管网页登录环境未能匹配该账号")
	}
	email, err := b.registeredCLIEmail(ctx, accountID)
	if err != nil {
		return nil, err
	}
	proxyURL, err := b.resolveDefaultProxyForAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if e := profile.SetDefaultProxy(proxyURL); e != nil {
		return nil, e
	}
	// 只读观测路径注入已有配额项目编号，不触发首次懒引导网络请求。
	b.attachCLIQuotaProject(ctx, accountID, profile, false)
	identity, err := profile.WhoAmI(ctx)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(identity.Email, email) {
		return nil, errors.New("网页登录的 Google 身份与登记邮箱不同")
	}
	return profile, nil
}

// 仅调用官方 CLI 同账号实例的只读接口，不接管会话、启动进程或签发网关密钥。
func (b *colabRuntimeBridge) observeRemoteNode(ctx context.Context, target pool.RemoteNodeTarget) (pool.RemoteNodeObservation, error) {
	profile, err := b.observationCLI(ctx, target.AccountID)
	if err != nil {
		return pool.RemoteNodeObservation{}, err
	}
	if profile == nil || target.Endpoint == "" {
		return pool.RemoteNodeObservation{}, errors.New("当前账号不支持远端实例核对")
	}
	info, err := profile.ObserveRuntime(ctx, target.Endpoint)
	if err != nil {
		return pool.RemoteNodeObservation{}, err
	}
	models := slices.Clone(info.Models)
	if len(info.Slugs) > 0 {
		resolved, err := b.resolveObservedModels(ctx, info.Slugs)
		if err != nil {
			return pool.RemoteNodeObservation{}, err
		}
		for _, model := range resolved {
			if !slices.Contains(models, model) {
				models = append(models, model)
			}
		}
	}
	return pool.RemoteNodeObservation{Models: models, StartedAt: info.StartedAt, EstimatedAt: info.EstimatedAt}, nil
}

var remoteSlugSeparator = regexp.MustCompile("[^A-Za-z0-9._-]+")

// 与 mm_downloader.py、gguf_resolver.py 的缓存目录命名一致。同一目录可能对应多个仓库，不能猜测。
func (b *colabRuntimeBridge) resolveObservedModels(ctx context.Context, slugs []string) ([]string, error) {
	rows, err := b.store.Reader().QueryContext(ctx, "SELECT DISTINCT model_repo FROM recipes WHERE model_repo <> ''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bySlug := make(map[string]string, len(slugs))
	for _, slug := range slugs {
		bySlug[slug] = ""
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		name = strings.TrimSpace(name)
		slug := strings.Trim(remoteSlugSeparator.ReplaceAllString(name, "_"), "_")
		if slug == "" {
			continue
		}
		slug = slug[:min(100, len(slug))]
		existing, wanted := bySlug[slug]
		if !wanted {
			continue
		}
		if existing != "" && existing != name {
			delete(bySlug, slug)
			continue
		}
		bySlug[slug] = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var models []string
	for _, slug := range slugs {
		if name := bySlug[slug]; name != "" {
			models = append(models, name)
			delete(bySlug, slug)
		}
	}
	return models, nil
}
