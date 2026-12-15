// 已确认的不限轮数胜卡只恢复入池工作，不能为此重新申请一张卡。
package racer

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 只保存身份与已核实规格，连接信息及凭据由恢复时的官方清单提供。
type pendingWinner struct {
	AccountID                 string
	Claim                     ReviewClaim
	GPUType                   string
	VRAMGB, DiskGB, CUPerHour float64
}

// 在等待同轮回执前保存，避免停机时只留下「已胜出」的日志却找不到实例。
func (c *continuousRun) pinWinner(w *winnerEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	card := w.res
	rec := c.record(w.account.id)
	claim := ReviewClaim{Kind: "legacy", PostIntent: true, ObservedAt: c.svc.nowUTC(), Endpoint: card.ColabEndpoint,
		Name: card.CLISessionName, NotebookHash: card.NotebookHash, Region: card.AllocatedRegion}
	if rec.Baseline != nil && rec.Baseline.Kind != "" {
		claim.Kind = rec.Baseline.Kind
	}
	if card.PublicV1Beta {
		claim.Kind = "public"
	} else if card.ManagedCLI {
		claim.Kind = "cli"
	}
	if list := AcceleratorPriority([]string{card.GPUType}); len(list) > 0 {
		claim.Accelerator = list[0]
	}
	for _, x := range rec.Claims {
		if x.Endpoint == claim.Endpoint {
			claim = x
			break
		}
	}
	c.owned = &pendingWinner{AccountID: w.account.id, Claim: claim, GPUType: card.GPUType, VRAMGB: card.VerifiedVRAMGB, DiskGB: card.DiskTotalGB, CUPerHour: card.CUPerHour}
	return c.saveLocked(c.ctx)
}

// 入池事务同时移除这张卡的标记，保留同轮其他仍要核对的回执。
func (c *continuousRun) afterWinnerCommit() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owned == nil {
		return ""
	}
	records := make(map[string]*reviewRecord, len(c.records))
	for id, r := range c.records {
		records[id] = r
		if id == c.owned.AccountID {
			item := *r
			item.Claims = slices.DeleteFunc(slices.Clone(r.Claims), func(x ReviewClaim) bool { return x.Endpoint == c.owned.Claim.Endpoint })
			records[id] = &item
		}
	}
	raw, _ := json.Marshal(reviewCheckpoint{Accounts: records, Alerts: c.alerts})
	return string(raw)
}

// 已核实释放或三次确认消失。写入失败时继续阻止派发，重启后仍可按原端点核对。
func (c *continuousRun) clearWinner() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.owned
	c.owned = nil
	if err := c.saveLocked(c.ctx); err != nil {
		c.owned = old
		return err
	}
	return nil
}

func (p *pendingWinner) card(mode string) *AllocateResult {
	return &AllocateResult{Mode: mode, AccountID: p.AccountID, ColabEndpoint: p.Claim.Endpoint,
		CLISessionName: p.Claim.Name, NotebookHash: p.Claim.NotebookHash, AllocatedRegion: p.Claim.Region,
		PublicV1Beta: p.Claim.Kind == "public", ManagedCLI: p.Claim.Kind == "cli", GPUType: p.GPUType,
		VRAMTotalGB: p.VRAMGB, VerifiedVRAMGB: p.VRAMGB, DiskTotalGB: p.DiskGB, CUPerHour: p.CUPerHour}
}

// 停止或升级只阻止新派发。已知胜卡使用独立的收尾上下文，复核只认原账号的那个端点。
// 第二个结果为 false 表示正在停机或已转交其他执行者，调用方不得代写终态。
func (c *continuousRun) recoverWinner(alert func(string, string)) (*winnerEntry, bool) {
	ctx := c.svc.shutdownContext()
	p := c.owned
	q := c.request(p.AccountID)
	q.Claims = []ReviewClaim{p.Claim}
	missing := 0
	started := time.Now()
	for ctx.Err() == nil {
		_, lost, _, err := c.checkWinner(ctx)
		if lost {
			return nil, false
		}
		var card *AllocateResult
		var absent bool
		if err == nil {
			if c.provider == nil || c.mode == string(core.ModeSimulation) {
				// 本地模拟分配器没有外部资源和凭据可查。
				card = p.card(c.mode)
			} else {
				var snap ReviewSnapshot
				snap, err = c.query(ctx, q)
				if err == nil && (q.Baseline == nil || (q.Baseline.Owner != "" && snap.Owner != q.Baseline.Owner) || snap.Kind != q.Baseline.Kind) {
					err = errors.New("原账号归属待确认")
				}
				if err == nil {
					for _, v := range snap.Owned {
						if v != nil && v.AccountID == p.AccountID && v.ColabEndpoint == p.Claim.Endpoint {
							item := *v
							card = &item
							// 清单可能只返回通用 A100 档位，保留本次胜出前已测量的规格。
							card.GPUType, card.VerifiedVRAMGB, card.VRAMTotalGB = p.GPUType, p.VRAMGB, p.VRAMGB
							card.DiskTotalGB, card.CUPerHour = p.DiskGB, p.CUPerHour
							break
						}
					}
					if card == nil && slices.Contains(snap.Registered, p.Claim.Endpoint) && slices.Contains(snap.Endpoints, p.Claim.Endpoint) {
						// 已被同步纳管，原子合并，不能因缺失新凭据覆盖已存凭据。
						card = p.card(c.mode)
					}
					absent = card == nil && !slices.Contains(snap.Endpoints, p.Claim.Endpoint) && matchesBaseline(snap, q.Baseline)
				}
			}
		}
		if card != nil {
			alias := ""
			if err := c.svc.store.Reader().QueryRowContext(ctx, "SELECT alias FROM accounts WHERE id=?", p.AccountID).Scan(&alias); err == nil {
				return &winnerEntry{account: candidateAccount{id: p.AccountID, alias: alias}, res: card, rechecked: true, checkpointed: true}, true
			}
		}
		if absent && time.Since(started) >= 30*time.Second {
			missing++
		} else {
			missing = 0
		}
		if missing >= 3 {
			c.released(p.AccountID, p.Claim.Endpoint)
			if c.clearWinner() == nil {
				alert(p.AccountID, "原胜卡连续三次不在官方清单，已确认无新增计费实例，未重复申请。")
				return nil, true
			}
		}
		if c.dueAlert("pending-winner") {
			alert(p.AccountID, "仍在核对已获得的胜卡，暂不释放或重新申请。请核对显卡池与官方会话。")
		}
		if !sleepWithCancel(ctx, 30*time.Second) {
			break
		}
	}
	return nil, false
}
