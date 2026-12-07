package supercharge

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// derateRig drives derateLocked one second at a time with a Tesla on a sound cable
type derateRig struct {
	m      *Manager
	l      *managedLp
	lp     LpSample
	sp     int
	panelV float64
	now    float64
}

func newDerateRig(t *testing.T) *derateRig {
	t.Helper()
	m := newTestManager(t)
	l := &managedLp{name: "lp", lp: &fakeLp{}}
	m.lps = append(m.lps, l)
	return &derateRig{m: m, l: l, sp: 28, panelV: 220,
		lp: LpSample{Key: "lp", Name: "Tesla", Connected: true, Wants: true, MinA: 2, MeasuredA: 28}}
}

// run steps n seconds and returns the last cap
func (r *derateRig) run(n int, carV float64) float64 {
	var res float64
	for range n {
		r.now++
		r.l.carVolts, r.l.carVoltsAt = carV, time.Now()
		res = r.m.derateLocked(r.l, r.lp, r.sp, r.panelV, r.now)
	}
	return res
}

func TestDerateDipsAndClears(t *testing.T) {
	r := newDerateRig(t)
	assert.Zero(t, r.run(30, 212), "full current, steady")

	r.lp.MeasuredA = 21 // 75 % of 28
	assert.Zero(t, r.run(15, 213), "not held long enough yet")
	assert.Equal(t, derateDipA, r.run(1, 213), "15 s derated on a sound cable: dip")
	assert.Equal(t, derateDipA, r.run(23, 220), "the dip holds")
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
	assert.Equal(t, derateDipA, r.run(16, 213))
	r.run(24, 220)
	assert.Equal(t, 28, r.l.der.dipFrom)
	r.run(61, 213) // still 21 A at the same setpoint: not cleared
	assert.True(t, r.l.der.stuck)
	assert.Zero(t, r.run(120, 213), "no second dip (HA restarts it)")

	r.sp = 26 // nor when the setpoint moves
	r.lp.MeasuredA = 19.5
	assert.Zero(t, r.run(60, 213))

	r.lp.Connected = false // a new plug-in: a new chance
	r.run(1, 213)
	r.lp.Connected = true
	assert.Equal(t, derateDipA, r.run(37, 213))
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
	assert.Equal(t, derateDipA, r.run(1, 213), "stood down: no bursts, so a dip")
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
	assert.Equal(t, derateDipA, r.m.dipCapLocked("lp"), "the loadpoint's own cycle sees the dip too (Clamp)")

	r.lp.Connected = false
	r.run(1, 0)
	assert.Equal(t, derate{}, r.l.der)
}

func TestDerateClearedAtALowerSetpoint(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, derateDipA, r.run(16, 213))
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
	assert.False(t, r.l.der.stuck)
}

func TestDerateAgainSoonAfterAClearEndsDips(t *testing.T) {
	r := newDerateRig(t)
	r.run(25, 212)
	r.lp.MeasuredA = 21
	assert.Equal(t, derateDipA, r.run(16, 213))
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
	r.run(int(derateRelapseS), 212)

	r.lp.MeasuredA = 21
	assert.Equal(t, derateDipA, r.run(16, 213), "the grid sagged again much later: a new dip")
}
