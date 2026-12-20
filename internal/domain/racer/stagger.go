// 本文件实现多账号持续抢卡的流水线错峰分波调度器，消除谷歌长耗时队列带来的约 30 秒空窗。
package racer

import (
	"fmt"
	"strings"
	"time"
)

const (
	// staggerLiveMinStep 实机模式下相邻发车波次的最小步长，防止高频连发冲击代理与谷歌接口。
	staggerLiveMinStep = time.Second
	// staggerSimMinStep 演练模式下相邻发车波次的最小步长，兼顾演示流畅度与单测速度。
	staggerSimMinStep = 50 * time.Millisecond
	// staggerMaxStep 相邻波次步长上限，避免设置极大轮询间隔时各波间隔过长。
	staggerMaxStep = 20 * time.Second
	// staggerLiveMinEMA 实机模式下自适应单波耗时滑动平均下界。
	staggerLiveMinEMA = time.Second
	// staggerSimMinEMA 演练模式下自适应单波耗时滑动平均下界。
	staggerSimMinEMA = 50 * time.Millisecond
	// staggerMaxEMA 自适应单波耗时滑动平均上界（覆盖异步分配 35~95 秒长耗时排队与开机周期）。
	staggerMaxEMA = 120 * time.Second
	// staggerHeavyInitialEMA 旗舰稀缺卡（G4/H100/A100-80GB）首波默认耗时估计，贴合实测约 30.5 秒排队加开销。
	staggerHeavyInitialEMA = 32 * time.Second
	// staggerStandardInitialEMA 常规显卡（A100-40GB/L4/T4）首波默认耗时估计，避免首轮过度拉宽。
	staggerStandardInitialEMA = 10 * time.Second
	// staggerLivePipelineWindow 实机流水线每轮平滑排空回外层刷新账号与代理槽位的周期。
	staggerLivePipelineWindow = 3 * time.Minute
	// staggerSimPipelineWindow 演练流水线平滑排空周期。
	staggerSimPipelineWindow = 30 * time.Second
)

// staggerWaveCount 根据当前可用账号数动态计算错峰波次数：
// 2 号分 2 波、3 号分 3 波、4~8 号分 4 波、9 号及以上分 5 波，兼顾每波并发度与时间覆盖密度。
func staggerWaveCount(activeAccounts int) int {
	switch {
	case activeAccounts <= 1:
		return 1
	case activeAccounts == 2:
		return 2
	case activeAccounts == 3:
		return 3
	case activeAccounts <= 8:
		return 4
	default:
		return 5
	}
}

// staggerInitialEMA 结合运行模式与目标档位给出首波耗时初值；首个真实账号完成一轮后立即切换为实测自适应值。
func staggerInitialEMA(mode string, priorities []string, interval time.Duration) time.Duration {
	if strings.EqualFold(strings.TrimSpace(mode), "simulation") {
		d := max(3*interval, 200*time.Millisecond)
		return min(d, 10*time.Second)
	}
	for _, tier := range priorities {
		u := strings.ToUpper(strings.TrimSpace(tier))
		if strings.Contains(u, "G4") || strings.Contains(u, "BLACKWELL") || strings.Contains(u, "H100") ||
			(strings.Contains(u, "A100") && strings.Contains(u, "80")) {
			return staggerHeavyInitialEMA
		}
	}
	return staggerStandardInitialEMA
}

type staggerAccountState struct {
	account         candidateAccount
	inFlight        int
	pendingReleases int
	waveStart       time.Time
	nextReadyAt     time.Time
	wavesCompleted  int
}

type staggerWaveDecision struct {
	picked         []candidateAccount
	waveSlot       int
	totalWaves     int
	step           time.Duration
	wait           time.Duration
	waitForOutcome bool
	noUsable       bool
}

// staggerScheduler 管理单段流水线窗口内多账号的分波轮转、同号互斥与自适应波距计算。
// 仅在 executeTask 调度主协程内调用，无需额外加锁。
type staggerScheduler struct {
	accounts       []*staggerAccountState
	byID           map[string]*staggerAccountState
	cursor         int
	waveIndex      int
	ema            time.Duration
	emaSamples     int
	interval       time.Duration
	minStep        time.Duration
	minEMA         time.Duration
	lastWaveAt     time.Time
	startedAt      time.Time
	pipelineWindow time.Duration
}

func newStaggerScheduler(
	eligible []candidateAccount,
	interval time.Duration,
	mode string,
	priorities []string,
	startedAt time.Time,
	pipelineWindow time.Duration,
	initCursor int,
	initEMA time.Duration,
	initSamples int,
) *staggerScheduler {
	minStep := staggerLiveMinStep
	minEMA := staggerLiveMinEMA
	defaultWin := staggerLivePipelineWindow
	if strings.EqualFold(strings.TrimSpace(mode), "simulation") {
		minStep = staggerSimMinStep
		minEMA = staggerSimMinEMA
		defaultWin = staggerSimPipelineWindow
	}
	if pipelineWindow <= 0 {
		pipelineWindow = defaultWin
	}
	ema := initEMA
	samples := initSamples
	if ema <= 0 {
		ema = staggerInitialEMA(mode, priorities, interval)
		samples = 0
	}
	if ema < minEMA {
		ema = minEMA
	}
	if ema > staggerMaxEMA {
		ema = staggerMaxEMA
	}
	cursor := 0
	if len(eligible) > 0 {
		cursor = ((initCursor % len(eligible)) + len(eligible)) % len(eligible)
	}
	accounts := make([]*staggerAccountState, len(eligible))
	byID := make(map[string]*staggerAccountState, len(eligible))
	for i, acc := range eligible {
		st := &staggerAccountState{account: acc}
		accounts[i] = st
		byID[acc.id] = st
	}
	return &staggerScheduler{
		accounts:       accounts,
		byID:           byID,
		cursor:         cursor,
		ema:            ema,
		emaSamples:     samples,
		interval:       interval,
		minStep:        minStep,
		minEMA:         minEMA,
		startedAt:      startedAt,
		pipelineWindow: pipelineWindow,
	}
}

func (s *staggerScheduler) deadline() time.Time {
	return s.startedAt.Add(s.pipelineWindow)
}

func (s *staggerScheduler) stepFor(waves int) time.Duration {
	if waves < 1 {
		waves = 1
	}
	cycle := s.ema + s.interval
	step := cycle / time.Duration(waves)
	if step < s.minStep {
		step = s.minStep
	}
	if step > staggerMaxStep {
		step = staggerMaxStep
	}
	return step
}

func (s *staggerScheduler) observeDuration(dur time.Duration) {
	if dur <= 0 {
		return
	}
	clamped := dur
	if clamped < s.minEMA {
		clamped = s.minEMA
	}
	if clamped > staggerMaxEMA {
		clamped = staggerMaxEMA
	}
	if s.emaSamples == 0 {
		s.ema = clamped
	} else {
		// 70% 历史 + 30% 最新：既迅速贴合谷歌真实排队时长，又避免单次网络波动打乱节拍。
		s.ema = time.Duration(float64(s.ema)*0.7 + float64(clamped)*0.3)
	}
	s.emaSamples++
}

func (s *staggerScheduler) noteTargetStart(accID string, now time.Time) {
	st := s.byID[accID]
	if st == nil {
		return
	}
	if st.inFlight == 0 && st.pendingReleases == 0 {
		st.waveStart = now
	}
	st.inFlight++
}

func (s *staggerScheduler) noteTargetDone(accID string, now time.Time, countForEMA bool) (becameIdle bool) {
	st := s.byID[accID]
	if st == nil {
		return false
	}
	if st.inFlight > 0 {
		st.inFlight--
	}
	if st.inFlight == 0 && st.pendingReleases == 0 {
		s.finishIdleAccount(st, now, countForEMA)
		return true
	}
	return false
}

func (s *staggerScheduler) noteReleaseStart(accID string) {
	st := s.byID[accID]
	if st == nil {
		return
	}
	st.pendingReleases++
}

func (s *staggerScheduler) noteReleaseDone(accID string, now time.Time, countForEMA bool) (becameIdle bool) {
	st := s.byID[accID]
	if st == nil {
		return false
	}
	if st.pendingReleases > 0 {
		st.pendingReleases--
	}
	if st.inFlight == 0 && st.pendingReleases == 0 {
		s.finishIdleAccount(st, now, countForEMA)
		return true
	}
	return false
}

func (s *staggerScheduler) finishIdleAccount(st *staggerAccountState, now time.Time, countForEMA bool) {
	if countForEMA && !st.waveStart.IsZero() {
		if dur := now.Sub(st.waveStart); dur > 0 {
			s.observeDuration(dur)
		}
	}
	st.waveStart = time.Time{}
	st.nextReadyAt = now.Add(s.interval)
	st.wavesCompleted++
}

func (s *staggerScheduler) accountByID(accID string) (candidateAccount, bool) {
	st := s.byID[accID]
	if st == nil {
		return candidateAccount{}, false
	}
	return st.account, true
}

// nextWave 计算当前时刻是否应发出一波新请求；保证同一账号绝不重叠发波且遵守单号轮询间隔。
func (s *staggerScheduler) nextWave(now time.Time, canDispatch func(accID string) bool) staggerWaveDecision {
	n := len(s.accounts)
	if n == 0 {
		return staggerWaveDecision{noUsable: true}
	}
	usable := 0
	busy := 0
	for _, st := range s.accounts {
		if st.inFlight > 0 || st.pendingReleases > 0 {
			usable++
			busy++
			continue
		}
		if canDispatch(st.account.id) {
			usable++
		}
	}
	if usable == 0 {
		return staggerWaveDecision{noUsable: true}
	}

	waves := staggerWaveCount(usable)
	slot := s.waveIndex % waves
	step := s.stepFor(waves)

	if !s.lastWaveAt.IsZero() {
		if sinceLast := now.Sub(s.lastWaveAt); sinceLast < step {
			return staggerWaveDecision{
				waveSlot:   slot + 1,
				totalWaves: waves,
				step:       step,
				wait:       step - sinceLast,
			}
		}
	}

	targetSize := usable / waves
	if slot < usable%waves {
		targetSize++
	}
	if targetSize < 1 {
		targetSize = 1
	}

	pickedIndices := make([]int, 0, targetSize)
	var earliestIdleReady time.Time
	var nearReadySlack time.Duration
	coalesceLimit := min(500*time.Millisecond, s.interval/2)

	for offset := 0; offset < n; offset++ {
		idx := (s.cursor + offset) % n
		st := s.accounts[idx]
		if st.inFlight > 0 || st.pendingReleases > 0 {
			continue
		}
		if !canDispatch(st.account.id) {
			continue
		}
		if !now.Before(st.nextReadyAt) {
			if len(pickedIndices) < targetSize {
				pickedIndices = append(pickedIndices, idx)
			}
		} else {
			if earliestIdleReady.IsZero() || st.nextReadyAt.Before(earliestIdleReady) {
				earliestIdleReady = st.nextReadyAt
			}
			if rem := st.nextReadyAt.Sub(now); rem <= coalesceLimit {
				if nearReadySlack == 0 || rem < nearReadySlack {
					nearReadySlack = rem
				}
			}
		}
	}

	// 同波同伴仅差 <=500ms 即可就绪时短等合并发波，保持波次配对整齐而不拖慢节拍。
	if len(pickedIndices) > 0 && len(pickedIndices) < targetSize && nearReadySlack > 0 {
		return staggerWaveDecision{
			waveSlot:   slot + 1,
			totalWaves: waves,
			step:       step,
			wait:       nearReadySlack,
		}
	}

	if len(pickedIndices) > 0 {
		picked := make([]candidateAccount, len(pickedIndices))
		for i, idx := range pickedIndices {
			picked[i] = s.accounts[idx].account
		}
		s.cursor = (pickedIndices[len(pickedIndices)-1] + 1) % n
		s.lastWaveAt = now
		s.waveIndex++
		return staggerWaveDecision{
			picked:     picked,
			waveSlot:   slot + 1,
			totalWaves: waves,
			step:       step,
		}
	}

	if !earliestIdleReady.IsZero() {
		return staggerWaveDecision{
			waveSlot:   slot + 1,
			totalWaves: waves,
			step:       step,
			wait:       earliestIdleReady.Sub(now),
		}
	}
	if busy > 0 {
		return staggerWaveDecision{
			waveSlot:       slot + 1,
			totalWaves:     waves,
			step:           step,
			waitForOutcome: true,
		}
	}
	return staggerWaveDecision{noUsable: true}
}

// remainingReadyDelay 返回流水线平滑排空后，距下一个可用账号达到轮询间隔的最短剩余等待时间。
// 若已有可用账号在排空期间度过轮询间隔，则返回 0，避免外层叠加多余休眠。
func (s *staggerScheduler) remainingReadyDelay(now time.Time, canDispatch func(accID string) bool) time.Duration {
	var minRem time.Duration
	found := false
	for _, st := range s.accounts {
		if !canDispatch(st.account.id) {
			continue
		}
		if st.nextReadyAt.IsZero() || !now.Before(st.nextReadyAt) {
			return 0
		}
		rem := st.nextReadyAt.Sub(now)
		if !found || rem < minRem {
			minRem = rem
			found = true
		}
	}
	if !found {
		return s.interval
	}
	return min(minRem, s.interval)
}

// restoreReadyTimes 继承上一错峰窗口尚未到期的账号 nextReadyAt，跨 3 分钟窗口严格守住单号长轮询间隔。
func (s *staggerScheduler) restoreReadyTimes(prev map[string]time.Time, now time.Time) {
	if s == nil || len(prev) == 0 {
		return
	}
	for id, readyAt := range prev {
		if readyAt.IsZero() || !readyAt.After(now) {
			continue
		}
		if st := s.byID[id]; st != nil && readyAt.After(st.nextReadyAt) {
			st.nextReadyAt = readyAt
		}
	}
}

func (s *staggerScheduler) snapshotState() (cursor int, ema time.Duration, samples int, nextReady map[string]time.Time) {
	if len(s.accounts) > 0 {
		nextReady = make(map[string]time.Time, len(s.accounts))
		for _, st := range s.accounts {
			if !st.nextReadyAt.IsZero() {
				nextReady[st.account.id] = st.nextReadyAt
			}
		}
	}
	return s.cursor, s.ema, s.emaSamples, nextReady
}

func formatWaveStepCN(d time.Duration) string {
	if d < time.Second {
		ms := max(1, int(d.Milliseconds()))
		return fmt.Sprintf("%d 毫秒", ms)
	}
	sec := d.Seconds()
	if sec >= 10 || d%time.Second == 0 {
		return fmt.Sprintf("%.0f 秒", sec)
	}
	return fmt.Sprintf("%.1f 秒", sec)
}
