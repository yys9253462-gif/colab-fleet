package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

var _ racer.ReviewProvider = (*colabRuntimeBridge)(nil)

// ReviewAllocation 只核对证据，释放与入池始终由任务执行者决定。
func (b *colabRuntimeBridge) ReviewAllocation(ctx context.Context, req racer.ReviewRequest) (racer.ReviewSnapshot, error) {
	var out racer.ReviewSnapshot
	if req.Mode == string(core.ModeSimulation) {
		out.Kind = "simulation"
		return out, nil
	}
	if req.Mode != string(core.ModeLive) || req.AccountID == "" {
		return out, errors.New("无法确认复核所属账号或模式")
	}
	email, err := b.registeredCLIEmail(ctx, req.AccountID)
	if err != nil {
		return out, err
	}
	out.Owner = core.HashToken(strings.ToLower(strings.TrimSpace(email)))
	profile, err := b.accountCLIUnverifiedFast(ctx, req.AccountID)
	if err != nil {
		return out, err
	}
	var cli *colab.Client
	var token string
	out.Kind = "cli"
	if profile == nil {
		cli, token, err = b.newColabClientForAccount(ctx, req.AccountID, nil)
		if err != nil {
			return out, err
		}
		out.Kind = "legacy"
		if cli.UsesPublicAPI() {
			out.Kind = "public"
		}
	}
	if prev := req.Baseline; prev != nil && ((prev.Owner != "" && prev.Owner != out.Owner) || (prev.Kind != "" && prev.Kind != out.Kind)) {
		return out, errors.New("复核期间账号绑定已变更，请核对云端实例")
	}
	if len(req.Claims) > 0 && (req.Baseline == nil || req.Baseline.Uncertain) {
		out.Uncertain = true
		return out, nil
	}
	for _, c := range req.Claims {
		if !c.Resolved && c.Kind != "" && c.Kind != out.Kind {
			return out, errors.New("账号与原申请通道不匹配")
		}
	}
	if profile != nil {
		rows, info, err := profile.TryReviewInventory(ctx, email)
		if err != nil {
			return out, err
		}
		if err = reviewCLI(req, &out, rows, info); err != nil {
			return out, err
		}
	} else if err = reviewWeb(ctx, cli, token, req, &out); err != nil {
		return out, err
	}
	slices.Sort(out.Endpoints)
	for _, card := range out.Owned {
		if card.GPUType == "A100" {
			b.measureAllocatedA100(ctx, racer.AllocateRequest{AccountID: req.AccountID}, profile, card)
		}
	}
	return out, nil
}

func recoveredCard(req racer.ReviewRequest, c racer.ReviewClaim, item colab.ListedAssignment) *racer.AllocateResult {
	spec := allocationHardwareSpec(item.PublicHardwareSpec())
	info := item.RuntimeProxyInfo
	var expires string
	if info.Token != "" {
		expires = info.ExpiresAt(time.Now().UTC()).Format(time.RFC3339)
	}
	return &racer.AllocateResult{
		Mode: req.Mode, AccountID: req.AccountID, AllocatedRegion: c.Region,
		RuntimeID: "node-race-" + uuid.NewString()[:10], ColabEndpoint: item.Endpoint,
		ManagedCLI: c.Kind == "cli", PublicV1Beta: c.Kind == "public",
		NotebookHash: c.NotebookHash, CLISessionName: item.CLISessionName,
		EndpointURL: info.URL, ProxyURL: info.URL, ProxyToken: info.Token, ProxyTokenExpiresAt: expires,
		GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB, DiskTotalGB: spec.DiskGB, CUPerHour: spec.CUPerHour,
	}
}

func bindRecovered(out *racer.ReviewSnapshot, req racer.ReviewRequest, c racer.ReviewClaim, item colab.ListedAssignment) {
	c.Endpoint = item.Endpoint
	out.BoundClaims = append(out.BoundClaims, c)
	out.Owned = append(out.Owned, recoveredCard(req, c, item))
}

func inOriginal(req racer.ReviewRequest, ep string) bool {
	return req.Baseline != nil && slices.Contains(req.Baseline.Endpoints, ep)
}

func reviewCLI(req racer.ReviewRequest, out *racer.ReviewSnapshot, rows []colab.CLIListedSession, info *colab.CCUInfo) error {
	if info == nil || info.BalanceUnavailable {
		return errors.New("CLI 未返回可核对的用量")
	}
	if _, err := colab.LegacyInventoryEndpoints(info, colab.CLIAssignments(rows)); err != nil {
		return err
	}
	out.Rate = info.ConsumptionRateHourly
	var unidentified []colab.CLIListedSession
	used := make([]bool, len(req.Claims))
	// 先识别已知会话名或确定的端点。明确名称不能被另一个同型号的新实例取代。
	for _, row := range rows {
		out.Endpoints = append(out.Endpoints, row.Endpoint)
		if inOriginal(req, row.Endpoint) {
			continue
		}
		i := slices.IndexFunc(req.Claims, func(c racer.ReviewClaim) bool {
			if c.Resolved || c.Kind != "cli" {
				return false
			}
			if c.Endpoint != "" {
				return c.Endpoint == row.Endpoint && (row.Name == "" || row.Name == c.Name)
			}
			return row.Name != "" && row.Name == c.Name
		})
		if i < 0 || used[i] {
			if row.Name == "" {
				unidentified = append(unidentified, row)
			} else {
				out.Uncertain = true
			}
			continue
		}
		used[i] = true
		bindRecovered(out, req, req.Claims[i], row.Assignment())
	}
	if len(unidentified) == 0 {
		return nil
	}
	// 无名端点只能在申请前基线完整、仅有匹配数量的本任务同型号未决申请时认领。
	if req.Baseline == nil || req.Baseline.Uncertain || out.Uncertain || len(req.Baseline.Endpoints) != 0 || len(unidentified) > len(req.Claims)-len(out.Owned) {
		out.Uncertain = true
		return nil
	}
	var anonymous []racer.ReviewClaim
	for _, row := range unidentified {
		match := -1
		for i, c := range req.Claims {
			if !used[i] && !c.Resolved && c.Kind == "cli" && c.Endpoint == "" && c.Name != "" && c.Accelerator != "" && strings.EqualFold(c.Accelerator, row.Accelerator) {
				match = i
				break
			}
		}
		if match < 0 {
			out.Uncertain = true
			return nil
		}
		used[match] = true
		anonymous = append(anonymous, req.Claims[match])
	}
	for i, claim := range anonymous {
		bindRecovered(out, req, claim, unidentified[i].Assignment())
	}
	return nil
}

func reviewWeb(ctx context.Context, cli *colab.Client, token string, req racer.ReviewRequest, out *racer.ReviewSnapshot) error {
	var info *colab.CCUInfo
	var err error
	if !cli.UsesPublicAPI() {
		info, err = cli.GetCCUInfo(ctx, token)
		if err != nil {
			return err
		}
	}
	rows, err := cli.ListAssignments(ctx, token)
	if err != nil {
		return err
	}
	if info != nil {
		if _, err := colab.LegacyInventoryEndpoints(info, rows); err != nil {
			return err
		}
		out.Rate = info.ConsumptionRateHourly
	}
	pending := make(map[string]colab.ListedAssignment)
	seen := make(map[string]bool)
	for _, item := range rows {
		if seen[item.Endpoint] {
			return errors.New("重复的实例端点，暂停复核")
		}
		seen[item.Endpoint] = true
		out.Endpoints = append(out.Endpoints, item.Endpoint)
		if !inOriginal(req, item.Endpoint) {
			pending[item.Endpoint] = item
		}
	}
	for _, claim := range req.Claims {
		if claim.Resolved {
			continue
		}
		var item *colab.ListedAssignment
		if cli.UsesPublicAPI() {
			if claim.Endpoint == "" || inOriginal(req, claim.Endpoint) {
				out.Uncertain = true
				continue
			}
			item, err = cli.GetAssignment(ctx, token, claim.Endpoint)
			if err != nil {
				return err
			}
			if item == nil {
				if claim.Operation != "" {
					busy, e := cli.PublicOperationPending(ctx, token, claim.Operation)
					if e != nil {
						return e
					}
					if busy {
						out.Uncertain = true
					}
				}
				continue
			}
			if !seen[item.Endpoint] {
				// 运行时按编号已存在，但列表仍未更新。
				seen[item.Endpoint] = true
				out.Endpoints = append(out.Endpoints, item.Endpoint)
				pending[item.Endpoint] = *item
			}
		} else if claim.Endpoint != "" {
			if row, ok := pending[claim.Endpoint]; ok {
				item = &row
			}
		} else if claim.NotebookHash != "" && len(pending) > 0 {
			// 不用“本轮刚出现”推定归属，必须与该请求的笔记本标识对应。
			linked, e := cli.LookupNotebookAssignment(ctx, token, claim.NotebookHash, claim.Accelerator)
			if e != nil {
				return e
			}
			if linked != nil {
				if row, ok := pending[linked.Endpoint]; ok {
					if row.RuntimeProxyInfo.URL == "" {
						row.RuntimeProxyInfo = linked.RuntimeProxyInfo
					}
					if row.Accelerator == "" {
						row.Accelerator = linked.Accelerator
					}
					item = &row
				}
			}
		}
		if item == nil {
			continue
		}
		if _, ok := pending[item.Endpoint]; !ok {
			continue
		}
		if cli.UsesPublicAPI() && (item.RuntimeProxyInfo.URL == "" || item.RuntimeProxyInfo.Token == "" || item.RuntimeProxyInfo.TokenExpiresInSeconds <= 0) {
			out.Uncertain = true
			continue
		}
		bindRecovered(out, req, claim, *item)
		delete(pending, item.Endpoint)
	}
	if len(pending) > 0 {
		out.Uncertain = true
	}
	return nil
}
