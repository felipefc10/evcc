package supercharge

import (
	"context"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	dipA     = 5.0 // the defaults
	relapseS = 600.0
)

// derateRig drives derateLocked one second at a time with a Tesla on a sound cable
type derateRig struct {
	m      *Manager
	l      *managedLp
	lp     LpSample
	sp     int
	panelV float64
	now    float64
	soc    float64
	stop   bool // the last step asked for a stop
}

func newDerateRig(t *testing.T) *derateRig {
	t.Helper()
	m := newTestManager(t)
	l := &managedLp{name: "lp", lp: &fakeLp{}}
	m.lps = append(m.lps, l)
	m.cfg.Loadpoints["lp"] = LpConfig{Derate: true}
	m.cfg.Settings.DerateRestarts = 0 // dips only, unless a test asks for restarts
	return &derateRig{m: m, l: l, sp: 28, panelV: 220,
		lp: LpSample{Key: "lp", Name: "Tesla", Connected: true, Wants: true, MinA: 2, MeasuredA: 28}}
}

// run steps n seconds and returns the last cap
func (r *derateRig) run(n int, carV float64) float64 {
	var res float64
	for range n {
		r.now++
		r.l.carVolts, r.l.carVoltsAt = carV, time.Now()
		res, r.stop = r.m.derateLocked(r.l, r.lp, r.soc, r.sp, r.panelV, r.now)
	}
	return res
}

func TestDerateDipsAndClears(t *testing.T) {
	r := newDerateRig(t)
	assert.Zero(t, r.run(30, 212), "full current, steady")

	r.lp.MeasuredA = 21 // 75 % of 28
	assert.Zero(t, r.run(15, 213), "not held long enough yet")
	assert.Equal(t, dipA, r.run(1, 213), "15 s derated on a sound cable: dip")
	assert.Equal(t, dipA, r.run(23, 220), "the dip holds")
	r.sp = 5 // the controller follows the cap meanwhile
	r.lp.MeasuredA = 5
	assert.Zero(t, r.run(1, 225), "released after 24 s")

	r.sp, r.lp.MeasuredA = 28, 27.5
	r.run(1, 212)
	assert.Zero(t, r.l.der.checkUntil, "cleared")
	assert.NotZero(t, r.l.der.clearedAt)
	assert.Zero(t, r.m.dipCapLocked("lp"), "no cap once released")
}

func TestDerateFailedDipIsNotRepeated(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.run(24, 220)
	assert.Equal(t, 28, r.l.der.from)
	r.run(61, 213) // still 21 A at the same setpoint: not cleared
	assert.True(t, r.l.der.failed)
	assert.Zero(t, r.run(120, 213), "no second dip")
	assert.True(t, r.l.der.stuck, "and no restart allowed")

	r.sp = 26 // nor when the setpoint moves
	r.lp.MeasuredA = 19.5
	assert.Zero(t, r.run(60, 213))

	r.lp.Connected = false // a new plug-in: a new chance
	r.run(1, 213)
	r.lp.Connected = true
	assert.Equal(t, dipA, r.run(37, 213))
}

func TestDerateLeftAloneOnBadCableOrWhileSupercharging(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 200), "panel 220 V, car 200 V at 21 A: 0.95 ohm, the cable")
	assert.True(t, r.l.der.noted)

	r = newDerateRig(t)
	r.lp.Supercharge = true
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 213), "bursts clear it")
	r.m.stoodDown = "lp"
	assert.Equal(t, dipA, r.run(1, 213), "stood down: no bursts, so a dip")
}

func TestDerateNeedsSteadySetpointAndCarVolts(t *testing.T) {
	r := newDerateRig(t)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(19, 213), "setpoint not steady 20 s yet: a car ramping up")

	r = newDerateRig(t)
	r.run(25, 0)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 0), "no car voltage: nothing")

	r = newDerateRig(t)
	r.lp.Finished = true
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 213), "a finished car tapering is no derate")
}

func TestDerateCapAndResetOnUnplug(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	r.run(16, 213)
	r.m.start = time.Now().Add(-time.Duration(r.now * float64(time.Second))) // align the manager clock
	assert.Equal(t, dipA, r.m.dipCapLocked("lp"), "the loadpoint's own cycle sees the dip too (Clamp)")

	r.lp.Connected = false
	r.run(1, 0)
	assert.Equal(t, derate{}, r.l.der)
}

func TestDerateClearedAtALowerSetpoint(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.run(24, 220)

	r.sp, r.lp.MeasuredA = 5, 5 // the setpoint still at the dip: too early to tell
	r.run(1, 225)
	assert.NotZero(t, r.l.der.checkUntil)

	r.sp, r.lp.MeasuredA = 8, 7.8 // rising out of the dip, the car follows: too early to tell
	r.run(5, 222)
	assert.NotZero(t, r.l.der.checkUntil)

	r.sp, r.lp.MeasuredA = 20, 19.5 // a house load came on: the line now allows 20 A
	r.run(50, 214)
	assert.NotZero(t, r.l.der.checkUntil, "judged against the lower setpoint only at the end")
	r.run(5, 214)
	assert.Zero(t, r.l.der.checkUntil, "back at the new setpoint: cleared")
	assert.False(t, r.l.der.failed)
}

func TestDerateAgainSoonAfterAClearEndsDips(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.run(24, 220)
	r.lp.MeasuredA = 27.5
	r.run(1, 212)
	assert.NotZero(t, r.l.der.clearedAt, "cleared")

	r.lp.MeasuredA = 21 // derated again two minutes later
	r.run(100, 212)
	assert.Zero(t, r.run(60, 213), "no second dip")
	assert.True(t, r.l.der.stuck)
}

func TestDerateAgainLongAfterAClearDipsAgain(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	r.run(16, 213)
	r.run(24, 220)
	r.lp.MeasuredA = 27.5
	r.run(int(relapseS), 212)

	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213), "the grid sagged again much later: a new dip")
}

// failedDip runs a dip that does not clear the derate
func (r *derateRig) failedDip(t *testing.T) {
	t.Helper()
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.run(24+61, 213)
	assert.True(t, r.l.der.failed)
}

// restart runs until a restart stops the car, then the stop and the car's return at amps
func (r *derateRig) restart(t *testing.T, amps float64) {
	t.Helper()
	for n := 0; !r.stop; n++ {
		if n > 60 {
			t.Fatal("no restart")
		}
		assert.Zero(t, r.run(1, 213), "a restart is no dip")
	}
	r.run(3, 213)
	assert.True(t, r.stop, "held while the car still draws")
	r.sp, r.lp.MeasuredA = 0, 0
	r.run(1, 230)
	assert.False(t, r.stop, "stopped: resume")
	r.run(50, 230)
	assert.NotZero(t, r.l.der.drawUntil, "the check waits for the car to draw, not for the clock")
	r.sp, r.lp.MeasuredA = 28, amps
	r.run(1, 213)
	assert.NotZero(t, r.l.der.checkUntil)
}

func TestDerateRestartsAfterAFailedDip(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 2
	r.failedDip(t)
	r.restart(t, 27.5)
	r.run(1, 212)
	assert.NotZero(t, r.l.der.clearedAt, "the restart cleared it")
	assert.False(t, r.l.der.failed)

	r.run(int(relapseS), 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213), "derated again much later: a dip first")
}

func TestDerateRestartsAreLimited(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 2
	r.failedDip(t)
	r.restart(t, 21)
	r.run(62, 213)
	r.restart(t, 21)
	r.run(62, 213)
	for range 600 {
		assert.Zero(t, r.run(1, 213))
		assert.False(t, r.stop, "two restarts taken: left derated")
	}
	assert.True(t, r.l.der.stuck)

	r.lp.Connected = false
	r.run(1, 0)
	assert.Zero(t, r.l.der.restarts, "a new plug-in starts afresh")
}

func TestDerateRestartsWhenBackSoonAfterADip(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 1
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.run(24, 220)
	r.lp.MeasuredA = 27.5
	r.run(100, 212)
	assert.NotZero(t, r.l.der.clearedAt)
	r.lp.MeasuredA = 21
	r.restart(t, 27.5)
}

func TestDerateRestartOfACarThatDoesNotStop(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 1
	r.m.cfg.Settings.DerateDipS = 0
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(16, 213))
	assert.True(t, r.stop, "no dip configured: a restart at once")
	r.run(int(derateStopS), 213)
	assert.False(t, r.stop, "let go after 30 s, stopped or not")
}

func TestDerateSwitchAndBatteryLevel(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Loadpoints["lp"] = LpConfig{}
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 213), "switched off on this loadpoint")

	r = newDerateRig(t)
	r.soc = 95
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Zero(t, r.run(60, 213), "near full a car tapers")
	r.m.cfg.Settings.DerateMaxSoc = 100
	assert.Equal(t, dipA, r.run(16, 213), "100 is no limit")
}

func TestDerateNoVerdictOnAPausedCar(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213))
	r.sp, r.lp.MeasuredA = 0, 0 // a house load pauses it during the check
	r.run(24+61, 230)
	assert.Zero(t, r.l.der.checkUntil)
	assert.False(t, r.l.der.failed)
}

func TestDerateFailureIsForgottenAtFullCurrent(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 2
	r.failedDip(t)
	r.lp.MeasuredA = 27.5 // it came back late, by itself
	r.run(5, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, dipA, r.run(16, 213), "a new derate: a dip, no restart")
}

func TestDerateMoreRestartsAllowedLater(t *testing.T) {
	r := newDerateRig(t)
	r.failedDip(t)
	r.run(30, 213)
	assert.True(t, r.l.der.stuck)
	r.m.cfg.Settings.DerateRestarts = 1
	r.restart(t, 27.5)
}

func TestDerateDipThatWouldNotLowerTheCar(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 1
	r.m.cfg.Settings.DerateDipA = 16
	r.sp, r.lp.MeasuredA = 20, 15
	r.run(36, 213)
	assert.True(t, r.stop, "a 16 A cap does nothing to a car at 15 A: a restart")
}

func TestDerateRestartedCarThatHasNoRoom(t *testing.T) {
	r := newDerateRig(t)
	r.m.cfg.Settings.DerateRestarts = 1
	r.m.cfg.Settings.DerateDipS = 0
	r.run(25, 212)
	r.lp.MeasuredA = 21
	r.run(16, 213)
	r.sp, r.lp.MeasuredA = 0, 0
	r.run(80, 230)
	assert.True(t, r.l.der.clearing())
	r.run(12, 230)
	assert.False(t, r.l.der.clearing(), "it waits for something else by now")
}

func TestDerateHoldsAWaitingCar(t *testing.T) {
	m := newTestManager(t)
	for i, name := range []string{"tesla", "waiting", "running"} {
		m.AddLoadpoint(i, name, &fakeLp{})
	}
	m.ctl.adopt("running", 0, 6)
	sample := func() []LpSample { return []LpSample{{Wants: true}, {Wants: true}, {Wants: true, MeasuredA: 6}} }
	lps := sample()
	m.holdWaitingLocked(lps)
	assert.True(t, lps[1].Wants, "nothing is being cleared")

	m.lps[0].der.dipUntil = 10
	m.holdWaitingLocked(lps)
	assert.True(t, lps[0].Wants)
	assert.False(t, lps[1].Wants, "not started on the freed share")
	assert.True(t, lps[2].Wants, "a charging car may use it")
}

type voltsLp struct {
	fakeLp
	volts float64
	err   error
	reads int
}

func (f *voltsLp) SuperchargeCarVolts() (float64, error) {
	f.reads++
	return f.volts, f.err
}

func TestDerateCarVoltsFollowTheCar(t *testing.T) {
	// the Tesla's own voltage comes through its dumb charger's meter, on the Wallbox too
	m := newTestManager(t)
	wb := &voltsLp{err: api.ErrNotAvailable}
	dumb := &voltsLp{volts: 215}
	m.AddLoadpoint(0, "wb", wb)
	m.AddLoadpoint(1, "dumb", dumb)
	l := m.lps[0]
	l.der.shortFrom = 1

	m.readCarVolts(l)
	assert.Zero(t, l.carVolts, "another car on the Wallbox: its voltage is unknown")
	assert.Zero(t, dumb.reads, "and the Tesla's is not taken for it")
	m.readCarVolts(l)
	assert.Equal(t, 1, wb.reads, "a meter without voltage is asked once")

	m.cars = []CarLocation{{Loadpoint: "dumb", At: "wb", Plugged: true}}
	m.readCarVolts(l)
	assert.Equal(t, 215.0, l.carVolts)

	// a dumb charger without that reading: the Wallbox's own, when it has one
	m.lps[1].noCarVolts, l.noCarVolts = true, false
	wb.volts, wb.err = 220, nil
	m.readCarVolts(l)
	assert.Equal(t, 220.0, l.carVolts)
}

// drawingLp reads its currents live from its state
type drawingLp struct{ fakeLp }

func (f *drawingLp) SuperchargeCurrents() ([]float64, error) { return f.st.ChargeCurrents, nil }

// houseMeter is the house load plus what the car draws
type houseMeter struct{ lp *drawingLp }

func (m houseMeter) CurrentPower() (float64, error) {
	return 700 + 230*m.lp.st.ChargeCurrents[0], nil
}

func TestDerateRestartReachesTheCharger(t *testing.T) {
	// a whole control step: the restart stops the car through the controller
	lp := &drawingLp{fakeLp{st: LpState{Title: "Tesla", ConfiguredPhases: 1, Connected: true, Enabled: true, Charging: true, DemandA: 14, MinA: 6, MaxA: 14, OfferedA: 14, ChargeCurrents: []float64{10}}}}
	m := NewManager(util.NewLogger("test"), memStore{}, nil, func(string, any) {}, Plant{Grid: houseMeter{lp}})
	m.cfg.Enabled = true
	m.cfg.Loadpoints = map[string]LpConfig{"lp": {Fast: true, Derate: true}}
	m.meter = m.meterFor(m.cfg)
	m.AddLoadpoint(0, "lp", lp)
	l := m.lps[0]
	m.armed, m.running = true, true
	m.ctl.Start(m.now(), false)
	m.ctl.adopt("lp", m.now(), 14)

	l.der.stopUntil = m.now() + derateStopS
	m.step(context.Background())
	assert.Zero(t, m.ctl.SetpointOf("lp"))
	require.NotNil(t, l.want)
	assert.Zero(t, *l.want, "the charger is told to stop")
	assert.Zero(t, m.clampLocked("lp", 14, 6, true, 14), "and its own cycle agrees")
	assert.True(t, m.stateLocked().Loadpoints[0].Derated)

	lp.st.ChargeCurrents = []float64{0}
	m.step(context.Background())
	assert.NotZero(t, l.der.drawUntil)
	assert.Zero(t, m.ctl.SetpointOf("lp"), "it waits the configured pause before resuming")
}

func TestDerateSettingsStayInOrder(t *testing.T) {
	s := DefaultSettings()
	s.DerateLowFrac, s.DerateHighFrac, s.DerateClearFrac = 0.8, 0.7, 0.6
	s.Sanitize()
	assert.Equal(t, 0.65, s.DerateLowFrac)
	assert.Equal(t, 0.75, s.DerateClearFrac)
}
