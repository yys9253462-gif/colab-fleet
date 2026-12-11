// 本文件实现多账号多区域并发抢卡核心状态机：显存防降级拦截、首胜即取消其余协程并释放重复卡。
package racer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type candidateAccount struct {
	id            string
	alias         string
	tier          string
	role          string
	status        string
	cuBalance     float64
	cooldownUntil string
	nativeCLI     bool
}

type probeOutcome struct {
	target             DispatchTarget
	res                *AllocateResult
	err                error
	step               *AllocationAttempt
	reportedAttempts   bool
	allCardsNoCapacity bool
}

type winnerEntry struct {
	account candidateAccount
	res     *AllocateResult
}

func (s *Service) executeTask(taskCtx context.Context, taskID string, req StartRacerRequest, regionCodes []string, actor, mode string) {
	defer s.unregisterActiveTask(taskID)
	runLog := &activeTaskLog{mode: mode}
	s.mu.Lock()
	s.activeLogs[taskID] = runLog
	s.mu.Unlock()

	dPool := newDialerPool()
	defer dPool.closeAll()

	priorities := req.GPUPriority
	if len(priorities) == 0 {
		priorities = []string{"A100-40GB", "L4-24GB", "T4-16GB"}
	}
	cards := AcceleratorPriority(priorities)
	untilSuccess := req.MaxAttempts == 0
	interval := time.Duration(req.IntervalSeconds * float64(time.Second))
	// 实机 live 模式强制轮询间隔不低于 1 秒以防高频探测触发谷歌风控封号；仅演练模式允许下探至 50ms 加速演示与单测。
	minInterval := 50 * time.Millisecond
	if mode == string(core.ModeLive) {
		minInterval = time.Second
	}
	if interval < minInterval {
		interval = minInterval
	}
	includeDirect := true
	if req.IncludeDirectRegion != nil {
		includeDirect = *req.IncludeDirectRegion
	}
	autoKeepAlive := true
	if req.AutoKeepAlive != nil {
		autoKeepAlive = *req.AutoKeepAlive
	}
	kaInterval := req.KeepAliveIntervalSec
	if kaInterval < 60 || kaInterval > 1800 {
		kaInterval = s.resolveDefaultKeepAliveInterval(taskCtx)
	}
	concurrency := req.RegionProbeConcurrency
	if concurrency < 1 {
		concurrency = 3
	}
	if concurrency > 6 {
		concurrency = 6
	}

	var (
		cancelledPeers     int
		releasedDuplicates int
		downgradeRejects   int
		cooldownSkips      int
		trippedProxyNodes  = make(map[string]struct{})
		regionCursor       = 0
	)

	emitWithCtx := func(pubCtx context.Context, evType, msg, accID, nodeID, region string, attempt int) {
		s.publishEvent(pubCtx, RacerLogEntry{
			Type:      evType,
			TaskID:    taskID,
			AccountID: accID,
			NodeID:    nodeID,
			Region:    region,
			Attempt:   attempt,
			Message:   msg,
		})
	}
	emit := func(evType, msg, accID, nodeID, region string, attempt int) {
		emitWithCtx(taskCtx, evType, msg, accID, nodeID, region, attempt)
	}
	emitFinal := func(evType, msg, accID, nodeID, region string, attempt int) {
		pubCtx, cancel := context.WithTimeout(context.WithoutCancel(taskCtx), 3*time.Second)
		defer cancel()
		emitWithCtx(pubCtx, evType, msg, accID, nodeID, region, attempt)
	}

	slots := s.resolveRegionSlots(taskCtx, req.MultiRegionEnabled, regionCodes, includeDirect)
	dPool.registerSlotClosers(slots)
	multiRegionActive := req.MultiRegionEnabled && len(slots) > 0

	modeText := "实机"
	if strings.EqualFold(mode, string(core.ModeSimulation)) {
		modeText = "演练"
	}
	multiRegionText := "关闭"
	if multiRegionActive {
		multiRegionText = "开启"
	}
	minVRAMPart := ""
	if req.MinVRAMGB > 0 {
		minVRAMPart = fmt.Sprintf("，最低显存：%.0fGB", req.MinVRAMGB)
	}
	emit("task_started",
		fmt.Sprintf("启动多账号并发抢卡任务「%s」（模式：%s，显卡优先级：%s%s，多区域：%s）",
			req.Name, modeText, strings.Join(priorities, " > "), minVRAMPart, multiRegionText),
		"", "", "", 0)
	s.persistTaskState(context.Background(), taskID, "running", runLog.entries, nil, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, "")

	var winner *winnerEntry
	attempt := 0
	finalStatus := "failed"
	var cleanupWarning, failureReason string
	var unconfirmed int
	var cancelPending context.CancelFunc
	recordUnconfirmed := func(detail, accID, endpoint, region string) {
		unconfirmed++
		untilSuccess = false
		req.MaxAttempts = attempt
		if cancelPending != nil {
			cancelPending()
		}
		cleanupWarning = fmt.Sprintf("有 %d 次云端申请或释放尚待核对。请在「账号」同步涉及的账号，再到「显卡池」扫描游离卡，核对后再重试。", unconfirmed)
		emitFinal("release_unconfirmed", detail, accID, endpoint, region, attempt)
	}
	releaseAllocated := func(accID string, result *AllocateResult) bool {
		verified, err := s.releaseWithGuard(taskCtx, ReleaseRequest{
			AccountID: accID, RuntimeID: result.RuntimeID, ColabEndpoint: result.ColabEndpoint,
			EndpointURL: result.EndpointURL, CLISessionName: result.CLISessionName, EnforceDoubleCheck: true, Mode: mode,
		})
		if !verified || err != nil {
			recordUnconfirmed(fmt.Sprintf("Google 尚未确认释放运行时 %s。", result.ColabEndpoint), accID, result.ColabEndpoint, result.AllocatedRegion)
			return false
		}
		return true
	}

	// 每个账号连续"全部区域都返回 503"的轮数：达到阈值时给出一次明确原因提示，
	// 避免日志里只有一长串同样的 503 而看不出是新号未接受服务条款还是真没库存。
	probedAccounts := make(map[string]bool) // 本任务实际发起过分配请求的账号，任务结束后做兜底核对
	noCapacityStreak := make(map[string]int)
	noCapacityHinted := make(map[string]bool)

	for untilSuccess || attempt < req.MaxAttempts {
		if taskCtx.Err() != nil {
			finalStatus = "cancelled"
			break
		}
		var storedStatus string
		if err := s.store.Reader().QueryRowContext(taskCtx, "SELECT status FROM racer_tasks WHERE id=?", taskID).Scan(&storedStatus); err != nil {
			if taskCtx.Err() != nil {
				finalStatus = "cancelled"
			} else {
				emitFinal("task_failed", "读取申请任务状态失败。", "", "", "", attempt)
			}
			break
		}
		if storedStatus == "cancelled" {
			finalStatus = "cancelled"
			break
		}
		attempt++

		eligible, skipped, loadErr := s.loadEligibleAccounts(taskCtx, mode, req.AccountIDs, req.ZeroCUT4, &cooldownSkips, emit, attempt)
		if loadErr != nil {
			emit("task_failed", "加载候选算力账号异常："+FormatProbeErrorCN(loadErr.Error()), "", "", "", attempt)
			break
		}
		if len(eligible) == 0 {
			if skipped.cooling > 0 && (untilSuccess || attempt < req.MaxAttempts) {
				emit("round_waiting", fmt.Sprintf("第 %d 轮：暂无立即可探测账号（%d 个处于限流冷却），等待下一轮", attempt, skipped.cooling), "", "", "", attempt)
				if !sleepWithCancel(taskCtx, interval) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			if len(skipped.occupied) > 0 {
				failureReason = fmt.Sprintf("账号「%s」已持有显卡，当前没有可申请的账号，抢卡已停止。", strings.Join(skipped.occupied, "、"))
			} else {
				failureReason = skipped.reason(req.ZeroCUT4)
			}
			break
		}

		var targets []DispatchTarget
		if multiRegionActive {
			targets, regionCursor = PlanRegionDispatch(eligible, slots, concurrency, regionCursor, trippedProxyNodes)
		}
		if len(targets) == 0 && req.MultiRegionEnabled && !includeDirect {
			failureReason = "所选地区当前没有可用代理，已按设置停止申请。请在「代理节点池」检查线路，或重新选择可用地区。"
			break
		}
		if len(targets) == 0 {
			for _, acc := range eligible {
				targets = append(targets, DispatchTarget{Account: acc})
			}
		}

		initial, queued := initialRegionTargets(targets, mode == string(core.ModeLive))
		routeSummaries := make([]string, 0, min(len(initial), 4))
		for i, tg := range initial {
			if i >= 4 {
				routeSummaries = append(routeSummaries, fmt.Sprintf("等共 %d 路", len(initial)))
				break
			}
			channel := "服务器直连"
			if tg.Slot != nil && !tg.Slot.IsDirect {
				channel = tg.Slot.DisplayLabel()
			}
			routeSummaries = append(routeSummaries, fmt.Sprintf("%s·%s", tg.Account.alias, channel))
		}
		planNote := ""
		if len(initial) < len(targets) {
			planNote = fmt.Sprintf("；另有 %d 路等待同账号上一份申请结果", len(targets)-len(initial))
		}
		emit("probe", fmt.Sprintf("第 %d 轮：派发 %d 路申请（%s → %s）%s", attempt, len(initial), strings.Join(routeSummaries, " / "), priorities[0], planNote), "", "", "", attempt)

		roundCtx, roundCancel := context.WithCancel(taskCtx)
		cancelPending = roundCancel
		outcomeCh := make(chan probeOutcome, len(targets)*3+4)
		var wg sync.WaitGroup
		usedBySlotAcc := make(map[string]map[string]struct{})
		remaining := 0
		launchTarget := func(target DispatchTarget) {
			remaining++
			probedAccounts[target.Account.id] = true
			if target.Slot != nil && target.Candidate != nil {
				key := target.Account.id + "|" + target.Slot.RegionCode
				if usedBySlotAcc[key] == nil {
					usedBySlotAcc[key] = make(map[string]struct{})
				}
				usedBySlotAcc[key][target.Candidate.NodeID] = struct{}{}
			}
			wg.Add(1)
			go func(tg DispatchTarget) {
				defer wg.Done()
				dial, dialErr := dPool.acquireDial(roundCtx, tg.Candidate)
				if dialErr != nil {
					reason := "出口连接未就绪，尚未发起申请"
					if roundCtx.Err() != nil {
						reason = "出口连接时本轮已取消，尚未发起申请"
					}
					outcomeCh <- probeOutcome{target: tg, step: &AllocationAttempt{
						Outcome: "skipped", Accelerator: cards[0], Position: 1, Total: len(cards), Remaining: cards[1:], Detail: reason,
					}}
					outcomeCh <- probeOutcome{target: tg, err: dialErr, reportedAttempts: true}
					return
				}
				allocReq := AllocateRequest{
					ZeroCUT4:       req.ZeroCUT4,
					IsDirect:       req.ZeroCUT4,
					AccountID:      tg.Account.id,
					AccountAlias:   tg.Account.alias,
					AccountTier:    tg.Account.tier,
					GPUPriority:    priorities,
					MinVRAMGB:      req.MinVRAMGB,
					AttemptIndex:   attempt,
					CLIBackoffMode: req.CLIBackoffMode,
					Mode:           mode,
				}
				// 逐卡回执与最终结果共用通道，只有调度协程写日志；同一出口的序号和先后次序保持一致。
				reportedAttempts := false
				capacityReceipts := 0
				allocReq.OnAttempt = func(step AllocationAttempt) {
					reportedAttempts = true
					if step.Outcome == "no_capacity" && step.HTTPStatus == 503 {
						capacityReceipts++
					}
					outcomeCh <- probeOutcome{target: tg, step: &step}
				}
				if tg.Slot != nil {
					allocReq.RegionCode = tg.Slot.RegionCode
					allocReq.RegionLabel = tg.Slot.DisplayLabel()
					allocReq.IsDirect = tg.Slot.IsDirect
				}
				if tg.Candidate != nil {
					allocReq.CandidateID = tg.Candidate.NodeID
					allocReq.DialContext = dial
				}
				res, err := s.allocator.Allocate(roundCtx, allocReq)
				outcomeCh <- probeOutcome{target: tg, res: res, err: err, reportedAttempts: reportedAttempts, allCardsNoCapacity: capacityReceipts == len(cards)}
			}(target)
		}

		launchNextCLIRegion := func(accountID string) {
			pending := queued[accountID]
			if len(pending) == 0 || roundCtx.Err() != nil || cleanupWarning != "" || failureReason != "" {
				return
			}
			queued[accountID] = pending[1:]
			launchTarget(pending[0])
		}
		for _, tg := range initial {
			launchTarget(tg)
		}

		var qualified []winnerEntry
		roundNoCapacity := make(map[string]bool) // 账号 -> 本轮是否全部为 503
		roundAlias := make(map[string]string)
		type allocationKey struct{ accountID, endpoint string }
		acknowledged := make(map[allocationKey]bool)
		roundCancelled := false

		for remaining > 0 {
			out := <-outcomeCh
			if out.step != nil {
				logAllocationAttempt(emitFinal, out.target, attempt, *out.step)
				continue
			}
			remaining--

			regionLabel := ""
			if out.target.Slot != nil {
				regionLabel = out.target.Slot.DisplayLabel()
			}

			if out.target.Account.id != "" {
				roundAlias[out.target.Account.id] = out.target.Account.alias
				// 分配器可对预检失败与创建失败返回同一错误；有逐卡明细时，统计只认实际创建回执。
				isNoCap := isNoCapacityErr(out.err) && (!out.reportedAttempts || out.allCardsNoCapacity)
				if prev, seen := roundNoCapacity[out.target.Account.id]; !seen {
					roundNoCapacity[out.target.Account.id] = isNoCap
				} else {
					roundNoCapacity[out.target.Account.id] = prev && isNoCap
				}
			}
			if out.err != nil {
				if req.ZeroCUT4 {
					failureReason = SanitizeErrorText(out.err.Error(), 280)
				}
				if errors.Is(out.err, colab.ErrRuntimeCleanupUnconfirmed) {
					// The provider may still be provisioning a billable runtime. Do not
					// start another attempt until the original ID has been reconciled.
					recordUnconfirmed(fmt.Sprintf("账号「%s」：%s", out.target.Account.alias, out.err), out.target.Account.id, "", regionLabel)
					continue
				}
				var rlErr *RateLimitError
				if errors.As(out.err, &rlErr) {
					cooldownSkips++
					s.markAccountCooldown(context.Background(), out.target.Account.id, rlErr.CooldownSeconds)
					emit("rate_limited", fmt.Sprintf("账号「%s」触发限流（HTTP %d），已独立冷却隔离 %d 秒",
						out.target.Account.alias, rlErr.StatusCode, rlErr.CooldownSeconds),
						out.target.Account.id, "", regionLabel, attempt)
					continue
				}
				if cleanupWarning != "" {
					// 其余已发出的申请仍需收取结果，但本轮不可再派发替补。
					continue
				}
				if errors.Is(out.err, context.Canceled) {
					if roundCancelled || taskCtx.Err() != nil {
						cancelledPeers++
						continue
					}
					emit("probe_error", fmt.Sprintf("账号「%s」探测被提前中断：%s",
						out.target.Account.alias, FormatProbeErrorCN(out.err.Error())),
						out.target.Account.id, "", regionLabel, attempt)
					continue
				}
				if errors.Is(out.err, context.DeadlineExceeded) {
					if roundCancelled || taskCtx.Err() != nil {
						cancelledPeers++
						continue
					}
					if out.target.Candidate != nil && !out.target.Candidate.IsDirect {
						trippedProxyNodes[out.target.Candidate.NodeID] = struct{}{}
						if out.target.Slot != nil {
							usedKey := out.target.Account.id + "|" + out.target.Slot.RegionCode
							if backup := pickCandidateFromSlot(*out.target.Slot, trippedProxyNodes, usedBySlotAcc[usedKey]); backup != nil {
								emit("region_failover",
									fmt.Sprintf("区域 %s 代理「%s」请求超时，已熔断并立即热切同国备胎「%s」",
										regionLabel, out.target.Candidate.NodeName, backup.NodeName),
									out.target.Account.id, "", regionLabel, attempt)
								nextTarget := DispatchTarget{Account: out.target.Account, Slot: out.target.Slot, Candidate: backup}
								launchTarget(nextTarget)
								continue
							}
						}
						emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」探测超时已任务内熔断",
							regionLabel, out.target.Candidate.NodeName),
							out.target.Account.id, "", regionLabel, attempt)
						continue
					}
					emit("probe_error", fmt.Sprintf("账号「%s」单路探测超时",
						out.target.Account.alias),
						out.target.Account.id, "", regionLabel, attempt)
					continue
				}
				var proxyErr *ProxyRouteError
				if errors.As(out.err, &proxyErr) && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
					trippedProxyNodes[out.target.Candidate.NodeID] = struct{}{}
					if !roundCancelled && out.target.Slot != nil {
						usedKey := out.target.Account.id + "|" + out.target.Slot.RegionCode
						if backup := pickCandidateFromSlot(*out.target.Slot, trippedProxyNodes, usedBySlotAcc[usedKey]); backup != nil {
							emit("region_failover",
								fmt.Sprintf("区域 %s 代理「%s」异常（%s），已熔断并立即热切同国备胎「%s」",
									regionLabel, out.target.Candidate.NodeName, FormatProbeErrorCN("代理出口："+proxyErr.Error()), backup.NodeName),
								out.target.Account.id, "", regionLabel, attempt)
							nextTarget := DispatchTarget{Account: out.target.Account, Slot: out.target.Slot, Candidate: backup}
							launchTarget(nextTarget)
							continue
						}
					}
					// 无备用节点时只记录本轮结果。
					tripNote := "已在本任务内熔断"
					if out.target.Slot != nil && len(out.target.Slot.Candidates) <= 1 {
						tripNote = "该地区无备用节点"
					}
					emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」本轮连接失败（%s）：%s",
						regionLabel, out.target.Candidate.NodeName, tripNote, FormatProbeErrorCN("代理出口："+proxyErr.Error())),
						out.target.Account.id, "", regionLabel, attempt)
					launchNextCLIRegion(out.target.Account.id)
					continue
				}
				if !out.reportedAttempts || !isNoCapacityErr(out.err) {
					emit("probe_error", fmt.Sprintf("账号「%s」探测失败：%s",
						out.target.Account.alias, FormatProbeErrorCN(out.err.Error())),
						out.target.Account.id, "", regionLabel, attempt)
				}
				if isNoCapacityErr(out.err) {
					launchNextCLIRegion(out.target.Account.id)
				}
				continue
			}

			if out.res == nil {
				continue
			}
			// Only the account and endpoint acknowledged by this allocation can
			// be claimed or released. Parallel probes can report the same handle.
			key := allocationKey{out.res.AccountID, strings.TrimSpace(out.res.ColabEndpoint)}
			if key.accountID != out.target.Account.id || key.endpoint == "" {
				recordUnconfirmed("Google 返回的分配结果缺少可核对的账号或运行时标识。", out.target.Account.id, "", regionLabel)
				continue
			}
			if acknowledged[key] {
				continue
			}
			acknowledged[key] = true
			if regionLabel != "" && out.res.AllocatedRegion == "" {
				out.res.AllocatedRegion = regionLabel
			}
			if taskCtx.Err() != nil {
				if releaseAllocated(out.target.Account.id, out.res) {
					emitFinal("cancelled_runtime_released", "已确认释放取消时刚创建的运行时。", out.target.Account.id, out.res.ColabEndpoint, out.res.AllocatedRegion, attempt)
				}
				continue
			}

			if reason := allocationRejection(priorities, req.MinVRAMGB, out.res); reason != "" {
				downgradeRejects++
				if !releaseAllocated(out.target.Account.id, out.res) {
					continue
				}
				if req.ZeroCUT4 || strings.TrimSpace(out.res.GPUType) == "" || (out.res.GPUType == "A100" && out.res.VerifiedVRAMGB == 0) {
					untilSuccess = false
					req.MaxAttempts = attempt
					failureReason = reason + "，本次实例已确认释放。请检查云端运行时连接后重试。"
				}
				emit("downgrade_rejected",
					fmt.Sprintf("账号「%s」%s，已确认释放本次实例", out.target.Account.alias, reason),
					out.target.Account.id, out.res.ColabEndpoint, out.res.AllocatedRegion, attempt)
				launchNextCLIRegion(out.target.Account.id)
				continue
			}

			if roundCancelled {
				if !releaseAllocated(out.target.Account.id, out.res) {
					continue
				}
				releasedDuplicates++
				emit("duplicate_released",
					fmt.Sprintf("取消边界捕获账号「%s」多余显卡 %s，已自动二次复核释放防双扣费",
						out.target.Account.alias, out.res.GPUType),
					out.target.Account.id, out.res.ColabEndpoint, out.res.AllocatedRegion, attempt)
				continue
			}

			qualified = append(qualified, winnerEntry{account: out.target.Account, res: out.res})
			roundCancelled = true
			roundCancel()
		}

		wg.Wait()
		roundCancel()
		cancelPending = nil

		// 已交给分配器的出口由各自的观察回调报告；只有仍在队列的出口可确认为从未启动。
		for _, account := range eligible {
			for _, target := range queued[account.id] {
				reason := "上一出口未满足继续派发的条件，本轮未启动此出口"
				switch {
				case len(qualified) > 0:
					reason = "已有符合条件的显卡，本轮未启动此出口"
				case cleanupWarning != "":
					reason = "云端申请或释放仍待核对，本轮未启动此出口"
				case taskCtx.Err() != nil:
					reason = "任务已停止，本轮未启动此出口"
				}
				logSkippedCards(emitFinal, target, attempt, cards, 1, len(cards), reason)
			}
		}
		if len(qualified) > 0 && multiRegionActive {
			logUnscheduledWinnerExits(emitFinal, attempt, eligible, slots, targets, cards, regionCodes)
		}

		for accID, allNoCap := range roundNoCapacity {
			if !allNoCap {
				noCapacityStreak[accID] = 0
				continue
			}
			noCapacityStreak[accID]++
			if noCapacityStreak[accID] >= noCapacityHintRounds && !noCapacityHinted[accID] {
				noCapacityHinted[accID] = true
				emit("no_capacity_hint", fmt.Sprintf(
					"账号「%s」已连续 %d 轮在所有区域都收到谷歌 503（%s 无空闲库存）。如果是新绑定或首次用于抢卡的 Colab 账号，"+
						"请先用该账号在浏览器打开 colab.research.google.com 接受服务条款并运行一次代码单元。"+
						"已使用过的账号可稍后再试，或在显卡优先级中选择其他可用档位。",
					roundAlias[accID], noCapacityStreak[accID], priorities[0]), accID, "", "", attempt)
			}
		}

		if len(qualified) > 0 {
			sort.Slice(qualified, func(i, j int) bool {
				return rankAllocation(qualified[i].res, priorities) < rankAllocation(qualified[j].res, priorities)
			})
			chosen := qualified[0]
			winner = &chosen
			for _, dup := range qualified[1:] {
				if !releaseAllocated(dup.account.id, dup.res) {
					continue
				}
				releasedDuplicates++
				emit("duplicate_released",
					fmt.Sprintf("同轮并发多余显卡 %s 已自动释放，保留最优显卡 %s", dup.res.GPUType, chosen.res.GPUType),
					dup.account.id, dup.res.ColabEndpoint, dup.res.AllocatedRegion, attempt)
			}
			if cancelledPeers > 0 {
				emit("peer_cancelled", fmt.Sprintf("已有达标显卡胜出，已立刻取消 %d 个在途并发探测协程", cancelledPeers), "", "", "", attempt)
			}
			finalStatus = "succeeded"
			break
		}

		if taskCtx.Err() != nil {
			finalStatus = "cancelled"
			break
		}
		if untilSuccess || attempt < req.MaxAttempts {
			if !sleepWithCancel(taskCtx, interval) {
				finalStatus = "cancelled"
				break
			}
		}
	}

	nowISO := core.UTCNowISO()
	if winner != nil && finalStatus == "succeeded" {
		saveCtx := context.Background()
		if winner.res.PublicV1Beta || winner.res.ManagedCLI {
			saveCtx = taskCtx
		}
		nodeID, saveErr := s.persistWinnerNode(saveCtx, taskID, winner, req, autoKeepAlive, kaInterval, nowISO)
		if saveErr != nil {
			finalStatus = "failed"
			if errors.Is(saveErr, context.Canceled) || saveCtx.Err() != nil {
				finalStatus = "cancelled"
			}
			message := "显卡未入池，已释放云端运行时。" + FormatProbeErrorCN(saveErr.Error())
			if !releaseAllocated(winner.account.id, winner.res) {
				message = cleanupWarning
			}
			emitFinal("task_"+finalStatus, message, winner.account.id, winner.res.ColabEndpoint, winner.res.AllocatedRegion, attempt)
			winner = nil
		} else {
			winner.res.RuntimeID = nodeID
			regionDisplay := strings.TrimSpace(winner.res.AllocatedRegion)
			if regionDisplay == "" {
				regionDisplay = "本机直连"
			}
			emitFinal("winner_locked",
				fmt.Sprintf("第 %d 轮抢卡成功！账号「%s」锁定 %s（%.1fGB，区域：%s）",
					attempt, winner.account.alias, winner.res.GPUType, winner.res.VerifiedVRAMGB, regionDisplay),
				winner.account.id, nodeID, regionDisplay, attempt)
		}
	} else if finalStatus == "cancelled" {
		emitFinal("task_cancelled", fmt.Sprintf("抢卡任务「%s」已停止。%s", req.Name, cleanupWarning), "", "", "", attempt)
	} else if cleanupWarning != "" {
		emitFinal("task_failed", cleanupWarning, "", "", "", attempt)
	} else if failureReason != "" {
		emitFinal("task_failed", failureReason, "", "", "", attempt)
	} else {
		emitFinal("task_failed", fmt.Sprintf("抢卡任务「%s」完成 %d 轮探测后暂未抢到达标显卡", req.Name, attempt), "", "", "", attempt)
	}

	s.persistTaskState(context.Background(), taskID, finalStatus, runLog.entries, winner, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, nowISO)
	if mode == string(core.ModeLive) && len(probedAccounts) > 0 {
		s.mu.RLock()
		hook := s.onTaskFinished
		s.mu.RUnlock()
		if hook != nil {
			ids := make([]string, 0, len(probedAccounts))
			for id := range probedAccounts {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			// 兜底：任何一路"已在谷歌侧建出但本站没锁住"的运行时，都会在这里被发现并纳管为正常卡，不会悄悄计费。
			go hook(ids)
		}
	}
	s.writeAudit(context.Background(), actor, "racer."+finalStatus, taskID, finalStatus,
		fmt.Sprintf("抢卡任务「%s」结束（状态：%s，轮次：%d，取消并发：%d，释放重复：%d，降级拦截：%d）",
			req.Name, finalStatus, attempt, cancelledPeers, releasedDuplicates, downgradeRejects), nowISO)

}

// noCapacityHintRounds 连续多少轮全部 503 后提示可能原因。
const noCapacityHintRounds = 3

// 判断机房库存只采用分配驱动的分类，代理 503 和无回执的申请单独核对。
func isNoCapacityErr(err error) bool {
	return errors.Is(err, colab.ErrNoCapacity) && !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed)
}
