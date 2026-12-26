package supercharge

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
)

// Derate: some cars (Tesla) cut their current by a quarter when their own voltage falls far below
// what they saw at rest, taking a grid sag for bad wiring, and keep the cut until the current drops.
// A short dip clears it without opening the contactor. When a dip does not, or the derate is soon
// back, the charge is stopped briefly and resumed, a limited number of times per plug-in: a grid that
// stays low derates the car again at once, and a car that limits itself (a cold battery, the taper)
// looks the same. While a burst may run the base phase between bursts is such a dip already, so the
// derate is left alone. Switched on per loadpoint (LpConfig.Derate), tuned by the derate settings.
// It needs the car's own voltage, from a charge meter that reports it (carVoltsFromLocked): that
// tells a sagging grid (panel and car sag together) from a bad cable (the car well below the panel),
// where the car is right and nothing is done.
const (
	derateSettleS    = 20.0 // the setpoint must be steady this long: a car still ramping is not derated
	derateStopS      = 30.0 // a restart resumes at the latest after this, stopped or not
	derateStartS     = 60.0 // a restarted car draws again within this once it may, or waits for something else
	derateVoltsFresh = 5 * time.Second
)

// derate is one loadpoint's derate tracking (managedLp.der)
type derate struct {
	setpoint   int     // setpoint last seen
	steadyFrom float64 // since when it has not moved
	shortFrom  float64 // since when the car draws a derated share, 0 when it does not
	noted      bool    // this derate was logged as left alone
	from       int     // the setpoint the last dip or restart was taken at
	dipUntil   float64 // a dip runs until then
	stopUntil  float64 // a restart holds the car stopped until it draws nothing, at the latest until then
	drawUntil  float64 // after a restart's stop: until when the car may start to draw again
	checkUntil float64 // after a dip or restart: until when the car may come back
	failed     bool    // the last dip or restart did not clear it: the next step is a restart
	restarts   int     // restarts taken since it was plugged in
	stuck      bool    // no restarts left: left derated until it is unplugged or more are allowed
	clearedAt  float64 // the last dip or restart cleared it then, 0 when none did
}

// clearing reports whether a dip or a restart is under way
func (d *derate) clearing() bool {
	return d.dipUntil > 0 || d.stopUntil > 0 || d.drawUntil > 0
}

// carVoltsFromLocked is the loadpoint whose charge meter reports the voltage of the car on l: the
// car's own dumb charger when car detection has that car on l and that meter has a voltage, else l
func (m *Manager) carVoltsFromLocked(l *managedLp) *managedLp {
	for _, c := range m.cars {
		if c.At == l.name && c.Plugged {
			if i := m.lpIndex(c.Loadpoint); i >= 0 && !m.lps[i].noCarVolts {
				return m.lps[i]
			}
		}
	}
	return l
}

// readCarVolts reads the car's own voltage outside the lock, only while a derate is suspected: a
// meter that reads a cloud api is not asked every second
func (m *Manager) readCarVolts(l *managedLp) {
	if l.der.shortFrom == 0 {
		return
	}
	m.mu.Lock()
	src := m.carVoltsFromLocked(l)
	m.mu.Unlock()
	if src.noCarVolts {
		return
	}
	v, err := src.lp.SuperchargeCarVolts()
	if errors.Is(err, api.ErrNotAvailable) {
		src.noCarVolts = true // this meter has no voltage, and never will
		return
	}
	if err == nil {
		l.carVolts, l.carVoltsAt = v, time.Now()
	}
}

// derateLocked tracks a derate on one loadpoint. It returns the current it must be capped at for a
// dip, 0 for no cap, and whether it must be stopped for a restart. lp is the step's sample, soc the
// car's battery level (0 unknown) and sp the controller's setpoint (single phase: load management
// refuses any other installation).
func (m *Manager) derateLocked(l *managedLp, lp LpSample, soc float64, sp int, panelVolts, now float64) (capA float64, stop bool) {
	d, s := &l.der, &m.cfg.Settings
	if !lp.Connected || !m.cfg.Loadpoints[l.name].Derate {
		*d = derate{}
		return 0, false
	}

	if now < d.dipUntil {
		return s.DerateDipA, false
	}
	if d.dipUntil > 0 {
		d.dipUntil, d.checkUntil = 0, now+s.DerateClearS
	}
	if d.stopUntil > 0 {
		// a start sent while the stop is still on its way to the car would replace it
		if now < d.stopUntil && lp.MeasuredA > finishedDrawA {
			return 0, true
		}
		d.stopUntil, d.drawUntil = 0, now+s.RestartDwellS+derateStartS
	}

	if sp != d.setpoint {
		d.setpoint, d.steadyFrom, d.shortFrom, d.noted = sp, now, 0, false
	}

	if d.drawUntil > 0 {
		switch {
		case lp.MeasuredA > finishedDrawA:
			d.drawUntil, d.checkUntil = 0, now+s.DerateClearS
		case now >= d.drawUntil:
			d.drawUntil = 0 // no room under the line, or its mode wants nothing: no verdict
		}
		return 0, false
	}
	if d.checkUntil > 0 {
		m.checkDerateLocked(d, lp, sp, now)
		return 0, false
	}

	steady := lp.Wants && !lp.Finished && float64(sp) > lp.MinA+1 && now-d.steadyFrom >= derateSettleS
	if steady && lp.MeasuredA >= s.DerateClearFrac*float64(sp) {
		d.failed = false // back by itself: the next derate is a new one
	}
	outOfRestarts := d.stuck && d.restarts >= s.DerateRestarts
	short := steady && !outOfRestarts &&
		(soc < s.DerateMaxSoc || s.DerateMaxSoc >= 100) &&
		lp.MeasuredA >= s.DerateLowFrac*float64(sp) && lp.MeasuredA <= s.DerateHighFrac*float64(sp)
	if !short {
		d.shortFrom = 0
		return 0, false
	}
	if d.shortFrom == 0 {
		d.shortFrom = now
	}
	if now-d.shortFrom < s.DerateHoldS {
		return 0, false
	}

	carVolts := l.carVolts
	if time.Since(l.carVoltsAt) > derateVoltsFresh || carVolts <= 0 || panelVolts <= 0 {
		return 0, false
	}
	if ohm := (panelVolts - carVolts) / lp.MeasuredA; ohm > s.DerateCableOhm {
		if !d.noted {
			d.noted = true
			m.log.INFO.Printf("%s: derated to %.1f A of %d A, left alone: %.0f V at the panel, %.0f V at the car (%.2f ohm in the cable, more than %.2f)",
				lp.Name, lp.MeasuredA, sp, panelVolts, carVolts, ohm, s.DerateCableOhm)
		}
		return 0, false
	}
	if lp.Supercharge && m.stoodDown == "" {
		if !d.noted {
			d.noted = true
			m.log.INFO.Printf("%s: derated to %.1f A of %d A while supercharging, left alone: the base phase between bursts clears it", lp.Name, lp.MeasuredA, sp)
		}
		return 0, false
	}

	held := ""
	if d.clearedAt > 0 {
		held = fmt.Sprintf(", %s after it was cleared", time.Duration((now-d.clearedAt)*float64(time.Second)).Round(time.Second))
	}
	what := fmt.Sprintf("%s: derated to %.1f A of %d A (%.0f V at the panel, %.0f V at the car%s)", lp.Name, lp.MeasuredA, sp, panelVolts, carVolts, held)

	relapsed := d.clearedAt > 0 && now-d.clearedAt < s.DerateRelapseS
	// a dip must lower what the car draws now
	canDip := s.DerateDipS > 0 && math.Max(s.DerateDipA, lp.MinA) < lp.MeasuredA-1
	d.from, d.shortFrom, d.clearedAt = sp, 0, 0
	switch {
	case !d.failed && !relapsed && canDip:
		m.log.INFO.Printf("%s, dipping to %.0f A for %.0f s", what, s.DerateDipA, s.DerateDipS)
		d.dipUntil = now + s.DerateDipS
		return s.DerateDipA, false
	case d.restarts < s.DerateRestarts:
		d.restarts++
		d.stuck = false
		m.log.INFO.Printf("%s, restarting the charge (%d of %d)", what, d.restarts, s.DerateRestarts)
		d.stopUntil = now + derateStopS
		return 0, true
	default:
		m.log.INFO.Printf("%s, left derated until unplugged: %d restarts taken", what, d.restarts)
		d.stuck, d.failed = true, true
		return 0, false
	}
}

// checkDerateLocked judges a dip or a restart: cleared when the car is back at the current it had.
// At the end, against a setpoint that came down meanwhile (a house load came on): a derated car draws
// a quarter less at any setpoint. Not earlier, while the setpoint still rises and the car follows it
// step by step. No verdict when it is paused or still held at the dip's current by then.
func (m *Manager) checkDerateLocked(d *derate, lp LpSample, sp int, now float64) {
	s := &m.cfg.Settings
	late := now >= d.checkUntil
	switch {
	case lp.MeasuredA >= s.DerateClearFrac*float64(d.from),
		late && float64(sp) > lp.MinA+1 && lp.MeasuredA >= s.DerateClearFrac*float64(sp):
		m.log.INFO.Printf("%s: derate cleared, back at %.1f A", lp.Name, lp.MeasuredA)
		d.checkUntil, d.clearedAt, d.failed = 0, now, false
	case late && float64(sp) <= math.Max(s.DerateDipA, lp.MinA)+1:
		d.checkUntil = 0
	case late:
		m.log.INFO.Printf("%s: derate not cleared (%.1f A of %d A)", lp.Name, lp.MeasuredA, d.from)
		d.checkUntil, d.failed = 0, true
	}
}

// holdWaitingLocked keeps a car waiting at 0 A from being started on the share a dip or a restart
// frees for a moment: it would be stopped again, or keep the other car out
func (m *Manager) holdWaitingLocked(lps []LpSample) {
	if !slices.ContainsFunc(m.lps, func(l *managedLp) bool { return l.der.clearing() }) {
		return
	}
	for i, l := range m.lps {
		if !l.der.clearing() && m.ctl.SetpointOf(l.name) == 0 && lps[i].MeasuredA <= finishedDrawA {
			lps[i].Wants, lps[i].Finished = false, true
		}
	}
}

// dipCapLocked is the current per phase a dip caps a loadpoint at, 0 when none runs
func (m *Manager) dipCapLocked(name string) float64 {
	if i := m.lpIndex(name); i >= 0 && m.now() < m.lps[i].der.dipUntil {
		return m.cfg.Settings.DerateDipA
	}
	return 0
}
