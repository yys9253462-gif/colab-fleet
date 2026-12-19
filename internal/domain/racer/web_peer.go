package racer

// 所有出口已返回后判断。未发申请、完整拒绝、已确认并释放的端点都不会留下待补查的创建线索。
// 首胜时对中断补查、不完整创建回执（WebRound.Incomplete）以及冷却中账号的未闭合线索均纳入胜出后补查，避免静默漏卡。
// 入池失败还要沿用原隔离流程，不能追加派发。
func (c *continuousRun) pendingWebReceipts(round *WebRound, winner *winnerEntry, interrupted map[string]bool) map[string]bool {
	var deferred map[string]bool
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, r := range c.records {
		isIncomplete := round.Blocked(id)
		isInterruptedRecheck := round.hasRecheck(id) && interrupted[id]
		if !isIncomplete && !isInterruptedRecheck && !r.Until.After(c.svc.nowUTC()) {
			continue
		}
		for _, claim := range r.Claims {
			if claim.Resolved || id == winner.account.id && claim.Endpoint == winner.res.ColabEndpoint {
				continue
			}
			missingLegacy := claim.Kind == "legacy" && claim.PostIntent && claim.Endpoint == ""
			missingPublic := claim.Kind == "public" && claim.Endpoint != "" && !round.Known(id, claim.Endpoint)
			missingCLI := claim.Kind == "cli" && (claim.Endpoint == "" || !round.Known(id, claim.Endpoint))
			missingIncomplete := isIncomplete && (claim.Endpoint == "" || !round.Known(id, claim.Endpoint))
			if missingLegacy || missingPublic || missingCLI || missingIncomplete {
				if deferred == nil {
					deferred = make(map[string]bool)
				}
				deferred[id] = r.Isolated
				break
			}
		}
	}
	return deferred
}
