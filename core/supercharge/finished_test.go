package supercharge

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tmState = "car/state"

// twoCars is the night of 2026-11-21: a Wallbox car at priority 9, a dumb charger car at 10
func twoCars(t *testing.T, cfg LpConfig) (*Manager, *fakeLp, *fakeLp) {
	t.Helper()
	m := NewManager(util.NewLogger("test"), memStore{}, nil, func(string, any) {}, Plant{Grid: fixedMeter(700)})
	m.cfg.Enabled = true
	m.cfg.MeterURI = ""
	m.cfg.FailsafeA = 7
	m.cfg.Loadpoints = map[string]LpConfig{"lp-2": cfg}
	m.cfg.sanitize()
	m.meter = m.meterFor(m.cfg)
	wb := &fakeLp{st: LpState{Title: "Wallbox", Vehicle: "Zoe", Priority: 9, ConfiguredPhases: 1, Connected: true, Enabled: true, DemandA: 32, MinA: 6, MaxA: 32}}
	dumb := &fakeLp{st: LpState{Title: "Dumb", Vehicle: "Tesla", Priority: 10, ConfiguredPhases: 1, Connected: true, Enabled: true, DemandA: 32, MinA: 2, MaxA: 32,
		Soc: 75, LimitSoc: 100, CarLimitSoc: 75}}
	m.AddLoadpoint(0, "lp-1", wb)
	m.AddLoadpoint(1, "lp-2", dumb)
	m.running, m.armed = true, true
	m.ctl.Start(m.now(), false)
	return m, wb, dumb
}

func say(m *Manager, v string) {
	m.feedsMu.Lock()
	m.texts[tmState] = v
	m.feedsMu.Unlock()
}

// advance moves the manager's clock on and runs one step
func advance(m *Manager, s float64) {
	m.start = m.start.Add(-time.Duration(s * float64(time.Second)))
	m.step(context.Background())
}

func view(m *Manager, name string) LpView {
	for _, v := range m.State().Loadpoints {
		if v.Name == name {
			return v
		}
	}
	return LpView{}
}

func TestLowerLimit(t *testing.T) {
	for _, c := range []struct{ evcc, car, want int }{
		{100, 75, 75}, // 21 Nov: evcc 100, the Tesla's own 75
		{75, 100, 75},
		{80, 0, 80}, // a car reporting no limit: evcc's alone
		{0, 0, 0},
		{0, 70, 70},
	} {
		assert.Equal(t, c.want, lowerLimit(LpState{LimitSoc: c.evcc, CarLimitSoc: c.car}), "%+v", c)
	}
}

func TestFinishedByState(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
	require.Equal(t, "Complete", m.cfg.Loadpoints["lp-2"].DoneValue, "default done value")

	say(m, "Charging")
	advance(m, 1)
	require.Empty(t, view(m, "lp-2").Finished)
	require.True(t, view(m, "lp-2").Wants)

	say(m, "Complete")
	advance(m, 1)
	v := view(m, "lp-2")
	require.NotEmpty(t, v.Finished)
	assert.False(t, v.Wants, "a finished car wants no share")
	assert.Contains(t, v.Finished, "Complete")

	// held at the rest current (the fail-safe), never more, never stopped
	assert.Equal(t, 7.0, m.Clamp("lp-2", 32, 2, true, 32))
	assert.Equal(t, 0.0, m.Clamp("lp-2", 0, 2, false, 0), "evcc's own stop still stops")
	assert.Equal(t, 0.0, m.Clamp("lp-2", 32, 2, false, 0), "a stopped finished car is not started again")

	// the Wallbox gets the share at once (without this the Tesla's priority kept it at 0)
	for range 5 {
		advance(m, 1)
	}
	assert.GreaterOrEqual(t, view(m, "lp-1").AllocatedA, 6)
	assert.Zero(t, view(m, "lp-2").AllocatedA)

	// the car asks for power again
	say(m, "Charging")
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
	assert.True(t, view(m, "lp-2").Wants)
}

func TestFinishedByStateEveryOtherValueAsks(t *testing.T) {
	for _, v := range []string{"Starting", "Stopped", "NoPower", "Disconnected"} {
		m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
		say(m, "Complete")
		advance(m, 1)
		require.NotEmpty(t, view(m, "lp-2").Finished)
		say(m, v)
		advance(m, 1)
		assert.Empty(t, view(m, "lp-2").Finished, v)
	}
}

func TestFinishedDoneValueIsTheSetting(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState, DoneValue: "full"})
	say(m, "Complete")
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
	say(m, "FULL") // case does not matter
	advance(m, 1)
	assert.NotEmpty(t, view(m, "lp-2").Finished)
}

func TestFinishedEndsWhenTheCarDraws(t *testing.T) {
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState, MeasureTopic: "car/amps"})
	m.feeds["car/amps"] = feedValue{v: 0, at: time.Now()}
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)

	// a stale "Complete" while the car starts by itself: its draw ends it
	m.feeds["car/amps"] = feedValue{v: 7, at: time.Now()}
	dumb.st.Charging = true
	advance(m, 1)
	require.Empty(t, view(m, "lp-2").Finished)

	// the unchanged "Complete" does not finish it again
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedEndsOnUnplug(t *testing.T) {
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)
	dumb.st.Connected = false
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedNotWhileOnAnotherCharger(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
	m.cars = []CarLocation{{Loadpoint: "lp-2", At: "lp-1"}}
	say(m, "Complete")
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished, "the car finished on the Wallbox, not here")
}

func TestCarFinishedWhereverItIs(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
	assert.False(t, m.CarFinished("lp-2"), "no state yet")
	for _, at := range []string{"lp-2", "lp-1"} {
		m.cars = []CarLocation{{Loadpoint: "lp-2", At: at}}
		say(m, "complete")
		assert.True(t, m.CarFinished("lp-2"), at)
		say(m, "Charging")
		assert.False(t, m.CarFinished("lp-2"), at)
	}
	say(m, "Complete")
	assert.False(t, m.CarFinished("lp-1"), "no state topic there")
	assert.False(t, m.CarFinished("gone"))
}

// standDown runs steps until the controller stands lp-2 down, or gives up
func standDown(t *testing.T, m *Manager) {
	t.Helper()
	for range 120 {
		advance(m, 1)
		if _, ok := m.ctl.Tel.StoodOff["lp-2"]; ok {
			return
		}
	}
	t.Fatal("lp-2 was never stood down")
}

func TestFinishedByLimitBackup(t *testing.T) {
	m, _, dumb := twoCars(t, LpConfig{}) // no state topic
	standDown(t, m)
	v := view(m, "lp-2")
	require.NotEmpty(t, v.Finished, "offered, drew nothing, at its own 75 %% limit")
	assert.Contains(t, v.Finished, "75 %")
	assert.Equal(t, 7.0, m.Clamp("lp-2", 32, 2, true, 32))

	// the SoC drifting down overnight is not the car asking
	dumb.st.Soc = 74
	advance(m, 60)
	assert.NotEmpty(t, view(m, "lp-2").Finished)

	// a raised limit is
	dumb.st.CarLimitSoc = 80
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedByLimitNotBelowTheLimit(t *testing.T) {
	m, _, dumb := twoCars(t, LpConfig{})
	dumb.st.Soc = 60 // cold battery, its own schedule, asleep: today's stand-down only
	standDown(t, m)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedByLimitNotWhenTheStateDecides(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Stopped") // at its limit, yet the car says it is not done
	standDown(t, m)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedByLimitWhileTheTopicIsSilent(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState}) // set, nothing received yet
	standDown(t, m)
	assert.NotEmpty(t, view(m, "lp-2").Finished)
}

func TestFinishedDoesNotArmTheLoop(t *testing.T) {
	m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)

	m.running, m.armed, m.armedWhy = false, false, ""
	m.lps = m.lps[1:] // only the finished car is plugged in
	m.Clamp("lp-2", 32, 2, true, 7)
	assert.Empty(t, m.armedWhy, "the finished car's own cycle does not arm")

	notify(m.wake)
	m.standby(context.Background())
	assert.False(t, m.armed)

	// it asks again: standby follows the state and arms
	say(m, "Charging")
	notify(m.wake)
	m.standby(context.Background())
	assert.True(t, m.armed)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedStateSeenBeforeConnectedStillCounts(t *testing.T) {
	// the add-on restarts with the car already Complete: the retained state arrives before
	// the charger reports the car connected
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState})
	dumb.st.Connected = false
	say(m, "Complete")
	advance(m, 1)
	require.Empty(t, view(m, "lp-2").Finished)
	dumb.st.Connected = true
	advance(m, 1)
	assert.NotEmpty(t, view(m, "lp-2").Finished)
}

func TestFinishedEndsWhenChargingWithoutAFeed(t *testing.T) {
	// no current feed at all: the charger's own status C says the car charges again
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)
	dumb.st.Charging = true
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedStoppedCarGetsNoCommand(t *testing.T) {
	// the limit backup finishes a car the stand-down already stopped: nothing may start it again
	m, _, dumb := twoCars(t, LpConfig{})
	standDown(t, m)
	require.NotEmpty(t, view(m, "lp-2").Finished)
	dumb.st.Enabled = false
	l := m.lps[1]
	l.mu.Lock()
	l.want = nil
	l.mu.Unlock()
	for range 5 {
		advance(m, 1)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	assert.Nil(t, l.want, "no command for a stopped finished car")
}

func TestFinishedStatusLagDoesNotEndIt(t *testing.T) {
	// 2026-11-21 sim: Complete arrives while evcc's own charger status still says charging
	// (it polls more slowly): that stale C must not end the finished state at once
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState})
	dumb.st.Charging = true
	say(m, "Complete")
	advance(m, 1)
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished, "the lagging status C must not end it")

	dumb.st.Charging = false // the status catches up
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)

	dumb.st.Charging = true // now it really charges again
	advance(m, 1)
	assert.Empty(t, view(m, "lp-2").Finished)
}

func TestFinishedHandBackIsRunningAtTheRestCurrent(t *testing.T) {
	// sim 2026-11-21 (sc11 scenario 4): the finished car starts by itself at the rest current; the
	// controller had paused it and must not read its draw as a car ignoring a pause
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)
	for range 3 {
		advance(m, 1)
	}
	say(m, "Charging")
	dumb.st.Charging = true
	advance(m, 1)
	require.Empty(t, view(m, "lp-2").Finished)
	st := m.ctl.state("lp-2")
	assert.False(t, st.paused, "handed back running")
	assert.GreaterOrEqual(t, m.ctl.SetpointOf("lp-2"), 7, "at least the rest current")
	assert.Greater(t, m.Clamp("lp-2", 32, 2, true, 7), 0.0, "its own cycle does not stop it")
}

func TestFinishedCarIsNeverStoppedByTheClamp(t *testing.T) {
	// 08:00, the cheap window ends: evcc's mode stops wanting current. A stop would wake the
	// finished car, so it stays enabled at the rest current, which it does not draw anyway.
	// 22 Nov live: also in standby (the other car done at 02:02, the loop disarmed at 02:07).
	for _, mode := range []string{"armed", "standby", "not answering"} {
		m, _, _ := twoCars(t, LpConfig{StateTopic: tmState})
		say(m, "Complete")
		advance(m, 1)
		require.NotEmpty(t, view(m, "lp-2").Finished)
		switch mode {
		case "standby":
			m.running, m.armed, m.armedWhy = false, false, ""
		case "not answering":
			m.heartbeat = time.Now().Add(-time.Hour)
		}
		rest := 7.0
		if mode == "not answering" {
			rest = 2 // never more than the minimum while the loop is not answering
		}
		assert.Equal(t, rest, m.Clamp("lp-2", 0, 2, true, 16), "%s: no stop", mode)
		assert.Equal(t, rest, m.Clamp("lp-2", 32, 2, true, 7), "%s: no raise", mode)
		assert.Equal(t, 0.0, m.Clamp("lp-2", 32, 2, false, 0), "%s: no start", mode)
		assert.Equal(t, math.Min(rest, 6), m.Clamp("lp-2", 6, 2, true, 7), "%s: never above what evcc asks", mode)
		if mode == "standby" {
			assert.Empty(t, m.armedWhy, "the finished car's own cycle does not arm")
		}
	}
}

func TestFinishedCarGetsNoControllerCommand(t *testing.T) {
	// a feed still showing a draw makes the paused finished car look like a car ignoring a pause:
	// the controller's repeated stops must not reach it (applied as 0 they would disable it)
	const feed = "car/current"
	m, _, dumb := twoCars(t, LpConfig{StateTopic: tmState, MeasureTopic: feed})
	draws := func() {
		m.feedsMu.Lock()
		m.feeds[feed] = feedValue{v: 3, at: time.Now()}
		m.feedsMu.Unlock()
	}
	draws()
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)
	dumb.st.DemandA = 0 // 08:00
	l := m.lps[1]
	for range 60 {
		draws()
		advance(m, 1)
		l.mu.Lock()
		if l.want != nil {
			assert.Equal(t, -1, *l.want, "only handed to its own cycle")
		}
		l.mu.Unlock()
	}
	require.NotEmpty(t, view(m, "lp-2").Finished)
}

// finishedWithin runs one-second steps until lp is finished, false when it is not within s seconds.
// idle says whether the no-uptake test fired for it on the way: a "not finished" then means a
// guard refused it, not that the path was never reached.
func finishedWithin(m *Manager, name string, s int) (finished, idle bool) {
	for range s {
		advance(m, 1)
		idle = idle || m.ctl.Tel.NoUptake[name]
		if view(m, name).Finished != "" {
			return true, idle
		}
	}
	return false, idle
}

// 30 Nov 2026: the Tesla finished, the Zoe stopped at 100 % alone on the Wallbox. With no rival there
// was no stand-down, so it was paused and resumed every 2 minutes until 08:00.
func TestFinishedAloneAtItsLimit(t *testing.T) {
	m, wb, _ := twoCars(t, LpConfig{StateTopic: tmState})
	say(m, "Complete")
	advance(m, 1)
	require.NotEmpty(t, view(m, "lp-2").Finished)

	wb.st.Soc, wb.st.LimitSoc = 100, 100 // evcc's 100 % is no limit to evcc, but the car is full
	finished, _ := finishedWithin(m, "lp-1", 90)
	require.True(t, finished, "offered, drew nothing, at its limit, alone")
	assert.Contains(t, view(m, "lp-1").Finished, "100 %")
	_, stood := m.ctl.Tel.StoodOff["lp-1"]
	assert.False(t, stood, "the stand-down still needs a rival")
	assert.Equal(t, 7.0, m.Clamp("lp-1", 32, 6, true, 32), "held enabled at the rest current, not stopped")
}

func TestFinishedAloneNotBelowTheLimit(t *testing.T) {
	m, wb, dumb := twoCars(t, LpConfig{})
	wb.st.Connected = false
	dumb.st.Soc = 60 // cold battery, its own schedule, asleep: asked again as today
	finished, idle := finishedWithin(m, "lp-2", 150)
	assert.True(t, idle)
	assert.False(t, finished)
}

func TestFinishedAloneTheStateStillDecides(t *testing.T) {
	m, wb, _ := twoCars(t, LpConfig{StateTopic: tmState})
	wb.st.Connected = false
	say(m, "Stopped") // at its 75 % limit, yet the car says it is not done
	finished, idle := finishedWithin(m, "lp-2", 150)
	assert.True(t, idle)
	assert.False(t, finished)
}

func TestFinishedAloneByTheBackup(t *testing.T) {
	m, wb, _ := twoCars(t, LpConfig{}) // no state topic, the Tesla at its own 75 %
	wb.st.Connected = false
	finished, _ := finishedWithin(m, "lp-2", 90)
	require.True(t, finished)
	assert.Contains(t, view(m, "lp-2").Finished, "75 %")
}
