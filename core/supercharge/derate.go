package supercharge

import (
	"errors"
	"time"

	"github.com/evcc-io/evcc/api"
)

// Derate: some cars (Tesla) cut their current by a quarter when their own voltage falls far below
// what they saw at rest, taking a grid sag for bad wiring, and keep the cut until the current drops.
// A short dip clears it without opening the contactor. While a burst may run the base phase between
// bursts is such a dip already, so the derate is left alone. Only for loadpoints whose charge meter
// reports the car's voltage: it tells a sagging grid (panel and car sag together) from a bad cable
// (the car well below the panel), where the car is right and nothing is done.
const (
	derateSettleS    = 20.0 // the setpoint must be steady this long: a car still ramping is not derated
	derateHoldS      = 15.0 // the shortfall must last this long
	derateLowFrac    = 0.60 // a derated car draws between these fractions of its setpoint
	derateHighFrac   = 0.85 // (a quarter off, with room for rounding and ripple)
	derateCableOhm   = 0.7  // above it the voltage is lost in the cable, not the grid
	derateDipA       = 5.0
	derateDipS       = 24.0 // shorter dips cleared it only sometimes (plan 2026-12-06, section 6)
	derateClearS     = 60.0 // after a dip the car must be back above derateClearFrac within this
	derateClearFrac  = 0.90
	derateRelapseS   = 600.0 // derated again this soon after a cleared dip: dips do not help here
	derateVoltsFresh = 5 * time.Second
)

// derate is one loadpoint's derate tracking (managedLp.der)
type derate struct {
	setpoint   int     // setpoint last seen
	steadyFrom float64 // since when it has not moved
	shortFrom  float64 // since when the car draws a derated share, 0 when it does not
	noted      bool    // this derate was logged as left alone
	dipUntil   float64 // a dip runs until then
	dipFrom    int     // the setpoint the dip was taken at
	checkUntil float64 // after a dip: until when the car may come back
	stuck      bool    // a dip did not clear it: no more dips until the car is unplugged
	clearedAt  float64 // the last dip cleared it then, 0 when none did
}

// readCarVolts reads the car's own voltage from the loadpoint's charge meter, outside the lock, only
// while a derate is suspected: a meter that reads a cloud api is not asked every second
func (l *managedLp) readCarVolts() {
	if l.noCarVolts || l.der.shortFrom == 0 {
		return
	}
	v, err := l.lp.SuperchargeCarVolts()
	if errors.Is(err, api.ErrNotAvailable) {
		l.noCarVolts = true // no voltage on this meter: the derate rule is off for good
		return
	}
	if err == nil {
		l.carVolts, l.carVoltsAt = v, time.Now()
	}
}

// derateLocked tracks a derate on one loadpoint and returns the current per phase it must be capped
// at for a dip, 0 for no cap. lp is the step's sample and sp the controller's setpoint (single phase:
// load management refuses any other installation).
func (m *Manager) derateLocked(l *managedLp, lp LpSample, sp int, panelVolts, now float64) float64 {
	d := &l.der
	if !lp.Connected {
		*d = derate{}
		return 0
	}

	if now < d.dipUntil {
		return derateDipA
	}
	if d.dipUntil > 0 {
		d.dipUntil, d.checkUntil = 0, now+derateClearS
	}

	if sp != d.setpoint {
		d.setpoint, d.steadyFrom, d.shortFrom, d.noted = sp, now, 0, false
	}

	if d.checkUntil > 0 {
		// back at the current it had: cleared. At the end, against a setpoint that came down meanwhile
		// (a house load came on): a derated car draws a quarter less at any setpoint. Not earlier,
		// while the setpoint still rises out of the dip and the car follows it step by step.
		back := float64(min(sp, d.dipFrom))
		switch {
		case lp.MeasuredA >= derateClearFrac*float64(d.dipFrom),
			now >= d.checkUntil && back > derateDipA+1 && lp.MeasuredA >= derateClearFrac*back:
			m.log.INFO.Printf("%s: derate cleared by the dip, back at %.1f A", lp.Name, lp.MeasuredA)
			d.checkUntil, d.clearedAt = 0, now
		case now >= d.checkUntil:
			// a grid that stays low derates it again at once, and a car that limits itself (a cold
			// battery, the taper) looks the same: one dip per plug-in, not one every minute
			m.log.INFO.Printf("%s: the dip did not clear the derate (%.1f A of %d A), no more dips until unplugged", lp.Name, lp.MeasuredA, d.dipFrom)
			d.checkUntil, d.stuck = 0, true
		}
		return 0
	}

	short := !d.stuck && lp.Wants && !lp.Finished && float64(sp) > lp.MinA+1 && now-d.steadyFrom >= derateSettleS &&
		lp.MeasuredA >= derateLowFrac*float64(sp) && lp.MeasuredA <= derateHighFrac*float64(sp)
	if !short {
		d.shortFrom = 0
		return 0
	}
	if d.shortFrom == 0 {
		d.shortFrom = now
	}
	if now-d.shortFrom < derateHoldS {
		return 0
	}

	carVolts := l.carVolts
	if time.Since(l.carVoltsAt) > derateVoltsFresh || carVolts <= 0 || panelVolts <= 0 {
		return 0
	}
	if ohm := (panelVolts - carVolts) / lp.MeasuredA; ohm > derateCableOhm {
		if !d.noted {
			d.noted = true
			m.log.INFO.Printf("%s: derated to %.1f A of %d A, left alone: %.0f V at the panel, %.0f V at the car (%.2f ohm in the cable, more than %.1f)",
				lp.Name, lp.MeasuredA, sp, panelVolts, carVolts, ohm, derateCableOhm)
		}
		return 0
	}
	if lp.Supercharge && m.stoodDown == "" {
		if !d.noted {
			d.noted = true
			m.log.INFO.Printf("%s: derated to %.1f A of %d A while supercharging, left alone: the base phase between bursts clears it", lp.Name, lp.MeasuredA, sp)
		}
		return 0
	}

	held := ""
	if d.clearedAt > 0 {
		after := time.Duration((now - d.clearedAt) * float64(time.Second)).Round(time.Second)
		if now-d.clearedAt < derateRelapseS {
			m.log.INFO.Printf("%s: derated again %s after the dip cleared it, no more dips until unplugged", lp.Name, after)
			d.stuck, d.shortFrom = true, 0
			return 0
		}
		held = ", " + after.String() + " after the last dip cleared it"
	}
	m.log.INFO.Printf("%s: derated to %.1f A of %d A (%.0f V at the panel, %.0f V at the car%s), dipping to %.0f A for %.0f s",
		lp.Name, lp.MeasuredA, sp, panelVolts, carVolts, held, derateDipA, derateDipS)
	d.dipFrom, d.dipUntil, d.clearedAt, d.shortFrom = sp, now+derateDipS, 0, 0
	return derateDipA
}

// dipCapLocked is the current per phase a dip caps a loadpoint at, 0 when none runs
func (m *Manager) dipCapLocked(name string) float64 {
	if i := m.lpIndex(name); i >= 0 && m.now() < m.lps[i].der.dipUntil {
		return derateDipA
	}
	return 0
}
