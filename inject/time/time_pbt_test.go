package time_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	stdtime "time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

var clockTestBaseWall = stdtime.Date(2026, 12, 18, 12, 0, 0, 0, stdtime.UTC)

type rateChoice struct {
	Num  int64 // rate = Num / 4.0 (1=0.25x, 2=0.5x, 4=1.0x, 8=2.0x, 16=4.0x)
	Rate float64
}

var testRates = []rateChoice{
	{Num: 4, Rate: 1.0},
	{Num: 1, Rate: 0.25},
	{Num: 2, Rate: 0.5},
	{Num: 8, Rate: 2.0},
	{Num: 16, Rate: 4.0},
}

type clockSUT struct {
	clk        *sim.Clock
	nc         *sim.NodeClock
	unbind     func()
	timers     []*injecttime.Timer
	tickers    []*injecttime.Ticker
	afterFuncs []*injecttime.Timer
	afFired    []*atomic.Bool
}

type timerModel struct {
	active       bool
	fired        bool
	unread       bool
	deadlineMono stdtime.Duration
}

type tickerModel struct {
	active   bool
	period   stdtime.Duration
	nextMono stdtime.Duration
	pending  bool
}

type afModel struct {
	active       bool
	fired        bool
	deadlineMono stdtime.Duration
}

type clockModel struct {
	baseWall   stdtime.Time
	t0         stdtime.Time
	lastNow    stdtime.Time
	rateNum    int64 // quarters: rate = rateNum / 4.0
	localMono  stdtime.Duration
	wallOffset stdtime.Duration
	hasJumped  bool
	timers     []timerModel
	tickers    []tickerModel
	afterFuncs []afModel
}

func newClockModel() clockModel {
	return clockModel{
		baseWall: clockTestBaseWall,
		t0:       clockTestBaseWall,
		lastNow:  clockTestBaseWall,
		rateNum:  4, // 1.0x
	}
}

func (m *clockModel) advanceLocal(delta stdtime.Duration) {
	m.localMono += delta
	for i := range m.timers {
		if m.timers[i].active && m.timers[i].deadlineMono <= m.localMono {
			m.timers[i].active = false
			m.timers[i].fired = true
			m.timers[i].unread = true
		}
	}
	for i := range m.afterFuncs {
		if m.afterFuncs[i].active && m.afterFuncs[i].deadlineMono <= m.localMono {
			m.afterFuncs[i].active = false
			m.afterFuncs[i].fired = true
		}
	}
	for i := range m.tickers {
		if m.tickers[i].active && !m.tickers[i].pending && m.tickers[i].nextMono <= m.localMono {
			m.tickers[i].pending = true
		}
	}
}

func (m *clockModel) expectedNow() stdtime.Time {
	return m.baseWall.Add(m.localMono + m.wallOffset)
}

func TestInjectTimeClockDriftAndTimerStatefulPBT(t *testing.T) {
	rateGen := gen.OneOf(testRates...)
	// Multiples of 4ms guarantee exact integer division across 0.25x, 0.5x, 1.0x, 2.0x, 4.0x.
	localDurGen := gen.IntRange[int64](1, 16).Map(func(k int64) stdtime.Duration {
		return stdtime.Duration(k) * 4 * stdtime.Millisecond
	})
	evenDurGen := gen.IntRange[int64](1, 8).Map(func(k int64) stdtime.Duration {
		return stdtime.Duration(k) * 8 * stdtime.Millisecond
	})
	jumpDeltaGen := gen.OneOf(
		-500*stdtime.Millisecond,
		-100*stdtime.Millisecond,
		-20*stdtime.Millisecond,
		+20*stdtime.Millisecond,
		+100*stdtime.Millisecond,
		+500*stdtime.Millisecond,
	)

	setRateRule := stateful.StaticRule("SetRate", 4, rateGen,
		func(sut *clockSUT, rc rateChoice) stdtime.Time {
			sut.clk.SetRate("n0", rc.Rate)
			return injecttime.Now()
		},
		func(m *clockModel, rc rateChoice, now stdtime.Time) error {
			if !m.hasJumped && now.Before(m.lastNow) {
				return fmt.Errorf("SetRate(%v): Now() moved backward from %v to %v without JumpWall", rc.Rate, m.lastNow, now)
			}
			m.rateNum = rc.Num
			m.lastNow = now
			return nil
		},
	)

	type sleepRes struct {
		trueElapsed  stdtime.Duration
		localElapsed stdtime.Duration
		now          stdtime.Time
	}
	sleepRule := stateful.StaticRule("Sleep", 4, localDurGen,
		func(_ *clockSUT, d stdtime.Duration) sleepRes {
			tTrue := stdtime.Now()
			tLocal := injecttime.Now()
			injecttime.Sleep(d)
			synctest.Wait()
			return sleepRes{
				trueElapsed:  stdtime.Since(tTrue),
				localElapsed: injecttime.Since(tLocal),
				now:          injecttime.Now(),
			}
		},
		func(m *clockModel, d stdtime.Duration, res sleepRes) error {
			wantTrue := d * 4 / stdtime.Duration(m.rateNum)
			if res.trueElapsed != wantTrue {
				return fmt.Errorf("Sleep(%v) at rate %v: trueElapsed=%v, want %v", d, float64(m.rateNum)/4.0, res.trueElapsed, wantTrue)
			}
			if res.localElapsed != d {
				return fmt.Errorf("Sleep(%v) at rate %v: localElapsed=%v, want %v", d, float64(m.rateNum)/4.0, res.localElapsed, d)
			}
			if !m.hasJumped && res.now.Before(m.lastNow) {
				return fmt.Errorf("Sleep(%v): Now() moved backward from %v to %v", d, m.lastNow, res.now)
			}
			m.advanceLocal(d)
			m.lastNow = res.now
			return nil
		},
	)

	type afterRes struct {
		trueElapsed  stdtime.Duration
		localElapsed stdtime.Duration
		firedWall    stdtime.Time
		now          stdtime.Time
	}
	afterRule := stateful.StaticRule("After", 3, localDurGen,
		func(_ *clockSUT, d stdtime.Duration) afterRes {
			tTrue := stdtime.Now()
			tLocal := injecttime.Now()
			wall := <-injecttime.After(d)
			synctest.Wait()
			return afterRes{
				trueElapsed:  stdtime.Since(tTrue),
				localElapsed: injecttime.Since(tLocal),
				firedWall:    wall,
				now:          injecttime.Now(),
			}
		},
		func(m *clockModel, d stdtime.Duration, res afterRes) error {
			wantTrue := d * 4 / stdtime.Duration(m.rateNum)
			if res.trueElapsed != wantTrue {
				return fmt.Errorf("After(%v) at rate %v: trueElapsed=%v, want %v", d, float64(m.rateNum)/4.0, res.trueElapsed, wantTrue)
			}
			if res.localElapsed != d {
				return fmt.Errorf("After(%v) at rate %v: localElapsed=%v, want %v", d, float64(m.rateNum)/4.0, res.localElapsed, d)
			}
			if !m.hasJumped && res.now.Before(m.lastNow) {
				return fmt.Errorf("After(%v): Now() moved backward from %v to %v", d, m.lastNow, res.now)
			}
			m.advanceLocal(d)
			if !res.firedWall.Equal(m.expectedNow()) {
				return fmt.Errorf("After(%v): firedWall=%v, want %v", d, res.firedWall, m.expectedNow())
			}
			m.lastNow = res.now
			return nil
		},
	)

	type midFlightArgs struct {
		Dur     stdtime.Duration
		NewRate rateChoice
	}
	midFlightGen := homun.Custom(func(s *homun.Source) midFlightArgs {
		return midFlightArgs{
			Dur:     s.Draw(evenDurGen),
			NewRate: s.Draw(rateGen),
		}
	})
	type midFlightRes struct {
		earlyFire    bool
		trueElapsed  stdtime.Duration
		localElapsed stdtime.Duration
		firedWall    stdtime.Time
		now          stdtime.Time
	}
	// Exercises After(d) firing at the exact local duration even when SetRate changes mid-flight.
	afterMidFlightRateRule := stateful.Rule("AfterMidFlightSetRate", 3,
		func(_ clockModel) homun.Gen[midFlightArgs] { return midFlightGen },
		func(sut *clockSUT, a midFlightArgs) midFlightRes {
			rateBefore := sut.clk.Rate("n0")
			rateNumBefore := int64(rateBefore * 4)

			tTrue := stdtime.Now()
			tLocal := injecttime.Now()
			ch := injecttime.After(a.Dur)

			type doneMsg struct {
				trueElapsed  stdtime.Duration
				localElapsed stdtime.Duration
				wall         stdtime.Time
			}
			done := make(chan doneMsg, 1)
			go func() {
				w := <-ch
				done <- doneMsg{
					trueElapsed:  stdtime.Since(tTrue),
					localElapsed: injecttime.Since(tLocal),
					wall:         w,
				}
			}()
			synctest.Wait()

			halfLocal := a.Dur / 2
			firstTrue := halfLocal * 4 / stdtime.Duration(rateNumBefore)
			stdtime.Sleep(firstTrue)
			synctest.Wait()

			select {
			case msg := <-done:
				return midFlightRes{
					earlyFire:    true,
					trueElapsed:  msg.trueElapsed,
					localElapsed: msg.localElapsed,
					firedWall:    msg.wall,
					now:          injecttime.Now(),
				}
			default:
			}

			sut.clk.SetRate("n0", a.NewRate.Rate)
			msg := <-done
			synctest.Wait()
			return midFlightRes{
				trueElapsed:  msg.trueElapsed,
				localElapsed: msg.localElapsed,
				firedWall:    msg.wall,
				now:          injecttime.Now(),
			}
		},
		func(m *clockModel, a midFlightArgs, res midFlightRes) error {
			if res.earlyFire {
				return fmt.Errorf("After(%v) fired early at half-duration (true=%v local=%v)", a.Dur, res.trueElapsed, res.localElapsed)
			}
			halfLocal := a.Dur / 2
			wantTrue := halfLocal*4/stdtime.Duration(m.rateNum) + halfLocal*4/stdtime.Duration(a.NewRate.Num)
			if res.trueElapsed != wantTrue {
				return fmt.Errorf("AfterMidFlightSetRate(%v, %v->%v): trueElapsed=%v, want %v",
					a.Dur, float64(m.rateNum)/4.0, a.NewRate.Rate, res.trueElapsed, wantTrue)
			}
			if res.localElapsed != a.Dur {
				return fmt.Errorf("AfterMidFlightSetRate(%v): localElapsed=%v, want %v", a.Dur, res.localElapsed, a.Dur)
			}
			m.rateNum = a.NewRate.Num
			m.advanceLocal(a.Dur)
			if !res.firedWall.Equal(m.expectedNow()) {
				return fmt.Errorf("AfterMidFlightSetRate(%v): firedWall=%v, want %v", a.Dur, res.firedWall, m.expectedNow())
			}
			m.lastNow = res.now
			return nil
		},
	)

	newTimerRule := stateful.Rule("NewTimer", 3,
		func(_ clockModel) homun.Gen[stdtime.Duration] { return localDurGen },
		func(sut *clockSUT, d stdtime.Duration) int {
			tm := injecttime.NewTimer(d)
			sut.timers = append(sut.timers, tm)
			return len(sut.timers) - 1
		},
		func(m *clockModel, d stdtime.Duration, idx int) error {
			if idx != len(m.timers) {
				return fmt.Errorf("NewTimer index mismatch: got %d, want %d", idx, len(m.timers))
			}
			m.timers = append(m.timers, timerModel{
				active:       true,
				deadlineMono: m.localMono + d,
			})
			return nil
		},
		stateful.RuleOpts[clockModel, stdtime.Duration]{
			Pre: func(m clockModel, _ stdtime.Duration) bool {
				return len(m.timers) < 6
			},
		},
	)

	type resetArgs struct {
		Idx int
		Dur stdtime.Duration
	}
	resetTimerRule := stateful.Rule("TimerReset", 3,
		func(m clockModel) homun.Gen[resetArgs] {
			maxIdx := max(len(m.timers)-1, 0)
			return homun.Custom(func(s *homun.Source) resetArgs {
				return resetArgs{
					Idx: s.Draw(gen.IntRange(0, maxIdx)),
					Dur: s.Draw(localDurGen),
				}
			})
		},
		func(sut *clockSUT, a resetArgs) bool {
			return sut.timers[a.Idx].Reset(a.Dur)
		},
		func(m *clockModel, a resetArgs, got bool) error {
			tm := &m.timers[a.Idx]
			want := tm.active || tm.unread
			if got != want {
				return fmt.Errorf("Timer[%d].Reset(%v) = %v, want %v (state=%+v)", a.Idx, a.Dur, got, want, *tm)
			}
			tm.active = true
			tm.fired = false
			tm.unread = false
			tm.deadlineMono = m.localMono + a.Dur
			return nil
		},
		stateful.RuleOpts[clockModel, resetArgs]{
			Pre: func(m clockModel, a resetArgs) bool {
				return a.Idx >= 0 && a.Idx < len(m.timers)
			},
		},
	)

	type stopRes struct {
		firstStop  bool
		secondStop bool
		hasTick    bool
	}
	stopTimerRule := stateful.Rule("TimerStop", 3,
		func(m clockModel) homun.Gen[int] {
			maxIdx := max(len(m.timers)-1, 0)
			return gen.IntRange(0, maxIdx)
		},
		func(sut *clockSUT, idx int) stopRes {
			tm := sut.timers[idx]
			first := tm.Stop()
			second := tm.Stop()
			hasTick := false
			select {
			case <-tm.C:
				hasTick = true
			default:
			}
			return stopRes{firstStop: first, secondStop: second, hasTick: hasTick}
		},
		func(m *clockModel, idx int, res stopRes) error {
			tm := &m.timers[idx]
			wantFirst := tm.active || tm.unread
			if res.firstStop != wantFirst {
				return fmt.Errorf("Timer[%d].Stop() = %v, want %v (state=%+v)", idx, res.firstStop, wantFirst, *tm)
			}
			if res.secondStop {
				return fmt.Errorf("Timer[%d] second Stop() = true, want false", idx)
			}
			if res.hasTick {
				return fmt.Errorf("Timer[%d].C still yielded a tick after Stop()", idx)
			}
			tm.active = false
			tm.unread = false
			return nil
		},
		stateful.RuleOpts[clockModel, int]{
			Pre: func(m clockModel, idx int) bool {
				return idx >= 0 && idx < len(m.timers)
			},
		},
	)

	type recvRes struct {
		received        bool
		wall            stdtime.Time
		stopAfterRecv   bool
		secondStopAfter bool
	}
	recvTimerRule := stateful.Rule("TimerReceive", 3,
		func(m clockModel) homun.Gen[int] {
			maxIdx := max(len(m.timers)-1, 0)
			return gen.IntRange(0, maxIdx)
		},
		func(sut *clockSUT, idx int) recvRes {
			tm := sut.timers[idx]
			var res recvRes
			select {
			case w := <-tm.C:
				res.received = true
				res.wall = w
				res.stopAfterRecv = tm.Stop()
				res.secondStopAfter = tm.Stop()
			default:
			}
			return res
		},
		func(m *clockModel, idx int, res recvRes) error {
			tm := &m.timers[idx]
			if tm.unread {
				if !res.received {
					return fmt.Errorf("Timer[%d] expected fired unread tick on C, got none", idx)
				}
				if res.wall.IsZero() {
					return fmt.Errorf("Timer[%d] received zero wall timestamp", idx)
				}
				if res.stopAfterRecv || res.secondStopAfter {
					return fmt.Errorf("Timer[%d] Stop() on fired+read timer = (%v, %v), want (false, false)",
						idx, res.stopAfterRecv, res.secondStopAfter)
				}
				tm.unread = false
				return nil
			}
			if res.received {
				return fmt.Errorf("Timer[%d] unexpectedly received tick %v (state=%+v)", idx, res.wall, *tm)
			}
			return nil
		},
		stateful.RuleOpts[clockModel, int]{
			Pre: func(m clockModel, idx int) bool {
				return idx >= 0 && idx < len(m.timers)
			},
		},
	)

	type jumpRes struct {
		beforeNow  stdtime.Time
		afterNow   stdtime.Time
		beforeMono stdtime.Duration
		afterMono  stdtime.Duration
	}
	jumpWallRule := stateful.StaticRule("JumpWall", 1, jumpDeltaGen,
		func(sut *clockSUT, delta stdtime.Duration) jumpRes {
			beforeNow := injecttime.Now()
			beforeMono := sut.nc.Mono()
			sut.clk.JumpWall("n0", delta)
			afterNow := injecttime.Now()
			afterMono := sut.nc.Mono()
			return jumpRes{
				beforeNow:  beforeNow,
				afterNow:   afterNow,
				beforeMono: beforeMono,
				afterMono:  afterMono,
			}
		},
		func(m *clockModel, delta stdtime.Duration, res jumpRes) error {
			if res.afterMono != res.beforeMono || res.afterMono != m.localMono {
				return fmt.Errorf("JumpWall(%v) mutated Mono: before=%v after=%v want=%v", delta, res.beforeMono, res.afterMono, m.localMono)
			}
			if got := res.afterNow.Sub(res.beforeNow); got != delta {
				return fmt.Errorf("JumpWall(%v) wall delta=%v, want %v", delta, got, delta)
			}
			m.wallOffset += delta
			m.hasJumped = true
			m.lastNow = res.afterNow
			return nil
		},
	)

	jumpMonoRule := stateful.StaticRule("JumpMono", 2, localDurGen,
		func(sut *clockSUT, delta stdtime.Duration) jumpRes {
			beforeNow := injecttime.Now()
			beforeMono := sut.nc.Mono()
			sut.clk.JumpMono("n0", delta)
			synctest.Wait()
			afterNow := injecttime.Now()
			afterMono := sut.nc.Mono()
			return jumpRes{
				beforeNow:  beforeNow,
				afterNow:   afterNow,
				beforeMono: beforeMono,
				afterMono:  afterMono,
			}
		},
		func(m *clockModel, delta stdtime.Duration, res jumpRes) error {
			if res.afterMono-res.beforeMono != delta || res.afterMono != m.localMono+delta {
				return fmt.Errorf("JumpMono(%v): Mono before=%v after=%v want=%v", delta, res.beforeMono, res.afterMono, m.localMono+delta)
			}
			if got := res.afterNow.Sub(res.beforeNow); got != delta {
				return fmt.Errorf("JumpMono(%v): Now delta=%v, want %v", delta, got, delta)
			}
			m.advanceLocal(delta)
			m.lastNow = res.afterNow
			return nil
		},
	)

	newTickerRule := stateful.Rule("NewTicker", 2,
		func(_ clockModel) homun.Gen[stdtime.Duration] { return localDurGen },
		func(sut *clockSUT, d stdtime.Duration) int {
			tk := injecttime.NewTicker(d)
			sut.tickers = append(sut.tickers, tk)
			return len(sut.tickers) - 1
		},
		func(m *clockModel, d stdtime.Duration, idx int) error {
			if idx != len(m.tickers) {
				return fmt.Errorf("NewTicker index mismatch: got %d, want %d", idx, len(m.tickers))
			}
			m.tickers = append(m.tickers, tickerModel{
				active:   true,
				period:   d,
				nextMono: m.localMono + d,
			})
			return nil
		},
		stateful.RuleOpts[clockModel, stdtime.Duration]{
			Pre: func(m clockModel, _ stdtime.Duration) bool {
				return len(m.tickers) < 3
			},
		},
	)

	type tickerRecvRes struct {
		received bool
		burst    bool
	}
	tickerRecvRule := stateful.Rule("TickerRecv", 2,
		func(m clockModel) homun.Gen[int] {
			return gen.IntRange(0, max(len(m.tickers)-1, 0))
		},
		func(sut *clockSUT, idx int) tickerRecvRes {
			tk := sut.tickers[idx]
			var res tickerRecvRes
			select {
			case <-tk.C:
				res.received = true
				synctest.Wait()
				select {
				case <-tk.C:
					res.burst = true
				default:
				}
			default:
			}
			return res
		},
		func(m *clockModel, idx int, res tickerRecvRes) error {
			tk := &m.tickers[idx]
			if res.burst {
				return fmt.Errorf("Ticker[%d] delivered burst tick", idx)
			}
			if res.received != tk.pending {
				return fmt.Errorf("Ticker[%d] recv=%v, want pending=%v (mono=%v next=%v)", idx, res.received, tk.pending, m.localMono, tk.nextMono)
			}
			if res.received {
				steps := (m.localMono - tk.nextMono) / tk.period
				tk.nextMono += (steps + 1) * tk.period
				tk.pending = false
			}
			return nil
		},
		stateful.RuleOpts[clockModel, int]{
			Pre: func(m clockModel, idx int) bool {
				return idx >= 0 && idx < len(m.tickers)
			},
		},
	)

	tickerStopRule := stateful.Rule("TickerStop", 1,
		func(m clockModel) homun.Gen[int] {
			return gen.IntRange(0, max(len(m.tickers)-1, 0))
		},
		func(sut *clockSUT, idx int) bool {
			tk := sut.tickers[idx]
			tk.Stop()
			select {
			case <-tk.C:
				return true
			default:
				return false
			}
		},
		func(m *clockModel, idx int, hasTick bool) error {
			if hasTick {
				return fmt.Errorf("Ticker[%d] delivered tick after Stop()", idx)
			}
			m.tickers[idx].active = false
			m.tickers[idx].pending = false
			return nil
		},
		stateful.RuleOpts[clockModel, int]{
			Pre: func(m clockModel, idx int) bool {
				return idx >= 0 && idx < len(m.tickers)
			},
		},
	)

	afterFuncRule := stateful.Rule("AfterFunc", 2,
		func(_ clockModel) homun.Gen[stdtime.Duration] { return localDurGen },
		func(sut *clockSUT, d stdtime.Duration) int {
			flag := &atomic.Bool{}
			tm := injecttime.AfterFunc(d, func() {
				flag.Store(true)
			})
			sut.afterFuncs = append(sut.afterFuncs, tm)
			sut.afFired = append(sut.afFired, flag)
			return len(sut.afterFuncs) - 1
		},
		func(m *clockModel, d stdtime.Duration, idx int) error {
			if idx != len(m.afterFuncs) {
				return fmt.Errorf("AfterFunc index mismatch: got %d, want %d", idx, len(m.afterFuncs))
			}
			m.afterFuncs = append(m.afterFuncs, afModel{
				active:       true,
				deadlineMono: m.localMono + d,
			})
			return nil
		},
		stateful.RuleOpts[clockModel, stdtime.Duration]{
			Pre: func(m clockModel, _ stdtime.Duration) bool {
				return len(m.afterFuncs) < 4
			},
		},
	)

	afterFuncStopRule := stateful.Rule("AfterFuncStop", 1,
		func(m clockModel) homun.Gen[int] {
			return gen.IntRange(0, max(len(m.afterFuncs)-1, 0))
		},
		func(sut *clockSUT, idx int) bool {
			return sut.afterFuncs[idx].Stop()
		},
		func(m *clockModel, idx int, got bool) error {
			af := &m.afterFuncs[idx]
			if got != af.active {
				return fmt.Errorf("AfterFunc[%d].Stop() = %v, want %v (state=%+v)", idx, got, af.active, *af)
			}
			af.active = false
			return nil
		},
		stateful.RuleOpts[clockModel, int]{
			Pre: func(m clockModel, idx int) bool {
				return idx >= 0 && idx < len(m.afterFuncs)
			},
		},
	)

	stateful.Run(t, stateful.Config[*clockSUT, clockModel]{
		MaxSteps:    24,
		UseSyncTest: true,
		NewSUT: func() *clockSUT {
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    []sim.NodeID{"n0"},
				BaseTime: clockTestBaseWall,
			})
			nc := clk.Node("n0")
			unbind := sim.BindClock(nc)
			return &clockSUT{
				clk:    clk,
				nc:     nc,
				unbind: unbind,
			}
		},
		CloseSUT: func(sut *clockSUT) {
			for _, tm := range sut.timers {
				tm.Stop()
			}
			for _, tk := range sut.tickers {
				tk.Stop()
			}
			for _, af := range sut.afterFuncs {
				af.Stop()
			}
			sut.clk.Close()
			sut.unbind()
			if sim.BoundClock() != nil {
				panic("sim.BoundClock() leaked after unbind")
			}
		},
		NewModel: newClockModel,
		Actions: []stateful.ActionSpec[*clockSUT, clockModel]{
			setRateRule,
			sleepRule,
			afterRule,
			afterMidFlightRateRule,
			newTimerRule,
			resetTimerRule,
			stopTimerRule,
			recvTimerRule,
			jumpWallRule,
			jumpMonoRule,
			newTickerRule,
			tickerRecvRule,
			tickerStopRule,
			afterFuncRule,
			afterFuncStopRule,
		},
		CheckInvariant: func(sut *clockSUT, m clockModel) error {
			now := injecttime.Now()
			wantNow := m.expectedNow()
			if !now.Equal(wantNow) {
				return fmt.Errorf("injecttime.Now() = %v, want %v (mono=%v offset=%v)", now, wantNow, m.localMono, m.wallOffset)
			}
			if got := injecttime.Since(m.t0); got != m.localMono+m.wallOffset {
				return fmt.Errorf("injecttime.Since(t0) = %v, want %v", got, m.localMono+m.wallOffset)
			}
			if !m.hasJumped {
				if now.Before(m.lastNow) {
					return fmt.Errorf("without JumpWall, Now()=%v < lastNow=%v", now, m.lastNow)
				}
				if got := injecttime.Since(m.t0); got != m.localMono {
					return fmt.Errorf("without JumpWall, Since(t0)=%v != rate-integrated mono=%v", got, m.localMono)
				}
			}
			if got := injecttime.Until(now.Add(25 * stdtime.Millisecond)); got != 25*stdtime.Millisecond {
				return fmt.Errorf("injecttime.Until(now+25ms) = %v, want 25ms", got)
			}
			if got := sut.nc.Mono(); got != m.localMono {
				return fmt.Errorf("NodeClock.Mono() = %v, want %v", got, m.localMono)
			}
			if got := sut.clk.Rate("n0"); got != float64(m.rateNum)/4.0 {
				return fmt.Errorf("Clock.Rate(n0) = %v, want %v", got, float64(m.rateNum)/4.0)
			}
			// Active unfired timers and already-drained/stopped timers must not have spurious ticks.
			for i, tm := range m.timers {
				if tm.active && tm.deadlineMono <= m.localMono {
					return fmt.Errorf("Timer[%d] still active past deadline %v <= mono %v", i, tm.deadlineMono, m.localMono)
				}
				if !tm.unread {
					select {
					case w := <-sut.timers[i].C:
						return fmt.Errorf("Timer[%d] produced spurious tick %v (state=%+v)", i, w, tm)
					default:
					}
				}
			}
			for i, af := range m.afterFuncs {
				if got := sut.afFired[i].Load(); got != af.fired {
					return fmt.Errorf("AfterFunc[%d] fired=%v, want %v (mono=%v deadline=%v)", i, got, af.fired, m.localMono, af.deadlineMono)
				}
			}
			for i, tk := range m.tickers {
				if !tk.pending {
					select {
					case w := <-sut.tickers[i].C:
						return fmt.Errorf("Ticker[%d] produced spurious tick %v (state=%+v mono=%v)", i, w, tk, m.localMono)
					default:
					}
				}
			}
			return nil
		},
		Final: func(t *homun.T, sut *clockSUT, m clockModel) {
			// Verify final Stop() contract on all remaining active and fired timers before bubble exit.
			for i, tm := range m.timers {
				switch {
				case tm.active:
					if !sut.timers[i].Stop() {
						t.Fatalf("final Stop() on active timer[%d] = false, want true", i)
					}
					if sut.timers[i].Stop() {
						t.Fatalf("final second Stop() on timer[%d] = true, want false", i)
					}
				case tm.unread:
					select {
					case <-sut.timers[i].C:
					default:
						t.Fatalf("final unread fired timer[%d] had no buffered tick", i)
					}
					if sut.timers[i].Stop() {
						t.Fatalf("final Stop() on fired+read timer[%d] = true, want false", i)
					}
				default:
					if sut.timers[i].Stop() {
						t.Fatalf("final Stop() on inactive timer[%d] = true, want false", i)
					}
				}
			}
		},
	}, homun.WithChecks(60), homun.WithWorkers(1), homun.WithNoCache())
}
