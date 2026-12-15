package racer

// 所有出口已返回后判断。未发申请、完整拒绝、已确认并释放的端点都不会留下待补查的创建线索。
// 只在本次胜出时跳过中断或冷却中的网页补查。入池失败还要沿用原隔离流程，不能追加派发。
func (c *continuousRun) pendingWebReceipts(round *WebRound, winner *winnerEntry, interrupted map[string]bool) map[string]bool {
	var deferred map[string]bool
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, r := range c.records {
		if !(round.recheck[id] && interrupted[id]) && !r.Until.After(c.svc.nowUTC()) {
			continue
		}
		for _, claim := range r.Claims {
			if claim.Resolved || id == winner.account.id && claim.Endpoint == winner.res.ColabEndpoint {
				continue
			}
			missingLegacy := claim.Kind == "legacy" && claim.PostIntent && claim.Endpoint == ""
			missingPublic := claim.Kind == "public" && claim.Endpoint != "" && !round.Known(id, claim.Endpoint)
			if missingLegacy || missingPublic {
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
