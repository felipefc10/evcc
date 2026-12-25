package supercharge

import (
	"fmt"
	"strings"
)

// A car that has finished charging by itself still looks like a car that wants current: evcc's own
// limit can be above the car's, and its mode logic keeps enabling it. Without this, the finished car
// keeps its share and its priority, and can take that share from a car that is charging.
//
// Finished, primary: the loadpoint's state topic (LpConfig.StateTopic, e.g. TeslaMate's charging_state)
// says the done value. Any other value means the car asks for power again.
// Finished, backup while no state has arrived: the car was offered current and drew nothing (the
// controller's stand-down) at the lower of evcc's limit and its own.
// Either way it is no longer finished once it draws after it was seen idle, is unplugged, or sits on
// another charger.
//
// A finished loadpoint wants no share and is held at the rest current, not stopped: a car that asks
// again can start by itself, and the most it adds before the loop reacts is the rest current.

const finishedDrawA = 0.5 // a car drawing more than this is charging, as for the stand-down

// wants is the sample's Wants: a finished loadpoint wants no share
func (l *managedLp) wants(st LpState) bool {
	return st.wants() && l.finished == ""
}

// lowerLimit is the lower of evcc's limit and the car's own, 0 when neither is set
func lowerLimit(st LpState) int {
	lim := st.LimitSoc
	if st.CarLimitSoc > 0 && (lim <= 0 || st.CarLimitSoc < lim) {
		lim = st.CarLimitSoc
	}
	return max(lim, 0)
}

// stateText returns the latest message on a state topic, ok false before the first one
func (m *Manager) stateText(topic string) (string, bool) {
	m.feedsMu.Lock()
	defer m.feedsMu.Unlock()
	v, ok := m.texts[topic]
	return v, ok
}

// elsewhereLocked reports whether car detection has this dumb loadpoint's car on another charger
func (m *Manager) elsewhereLocked(name string) bool {
	for _, c := range m.cars {
		if c.Loadpoint == name {
			return c.At != "" && c.At != name
		}
	}
	return false
}

// CarFinished reports whether the car of dumb loadpoint name says it finished by itself, on whichever
// charger it is: the loadpoint's own finished state ends when the car is on another one
func (m *Manager) CarFinished(name string) bool {
	m.mu.Lock()
	c := m.cfg.Loadpoints[name]
	m.mu.Unlock()
	v, ok := m.stateText(c.StateTopic)
	return ok && strings.EqualFold(v, c.DoneValue)
}

// restA is what a finished loadpoint is held at, per phase
func (m *Manager) restA(st LpState) int {
	return int(m.restCurrentLocked(st.MinA))
}

// setFinishedLocked finishes the loadpoint. limit is the limit it finished at, 0 when its state said so.
func (m *Manager) setFinishedLocked(l *managedLp, st LpState, why string, limit int) {
	l.finished, l.finishedAt, l.idleSeen = why, limit, false
	l.rest = m.restA(st)
	if m.running && st.Enabled {
		// replaces a pending controller command with the loadpoint's own cycle, which caps it
		// (clampLocked): a command applied directly could be a stop
		l.commanded = true
		l.setWant(-1, true)
	}
	m.log.INFO.Printf("%s: %s finished (%s), capped at %d A, its share goes to the other chargers",
		st.Title, orCar(st.Vehicle), why, l.rest)
}

// clearFinishedLocked ends the finished state, why says what ended it
func (m *Manager) clearFinishedLocked(l *managedLp, st LpState, why string) {
	l.finished, l.finishedAt = "", 0
	if st.Connected && st.Enabled {
		// the controller paused it when it stopped wanting, but it was left running at the rest
		// current: without this it reads the car's own restart as a car ignoring a pause and stops it
		m.ctl.adopt(l.name, m.now(), l.rest*max(st.Phases, 1))
	}
	m.log.INFO.Printf("%s: %s wants current again (%s)", st.Title, orCar(st.Vehicle), why)
}

// adopt takes over a loadpoint as running at amps, commanded now. Only the finished-car hand-back
// uses it, so the replayed control law is unchanged.
func (c *Controller) adopt(key string, t float64, amps int) {
	st := c.state(key)
	st.paused, st.setpoint, st.lastCmdT = false, amps, t
	st.lastStopT, st.stopBeganT = never, never
	st.floorSince, st.pendingSince, st.pendingDir = nil, nil, 0
	st.owesWrite, st.unanswered = false, 0
}

// orCar names the vehicle for the log, "the car" when evcc has none assigned
func orCar(v string) string {
	if v == "" {
		return "the car"
	}
	return v
}

// updateFinishedLocked follows the state topic and ends a finished state, before the sample is built
func (m *Manager) updateFinishedLocked(l *managedLp, st LpState, c LpConfig, measuredA float64, stale bool) {
	if c.StateTopic != "" {
		// act on a change only: a stale "done" must not finish the car again once it draws
		if v, ok := m.stateText(c.StateTopic); ok && v != l.stateSeen {
			switch {
			case !strings.EqualFold(v, c.DoneValue):
				l.stateSeen = v
				if l.finished != "" {
					m.clearFinishedLocked(l, st, "its state says "+v)
				}
			case l.finished != "":
				l.stateSeen = v
			case st.Connected && !m.elsewhereLocked(l.name):
				l.stateSeen = v
				m.setFinishedLocked(l, st, "its state says "+v, 0)
			}
			// else not here yet (not connected, or on another charger): look again next step
		}
	}
	if l.finished == "" {
		return
	}
	l.rest = m.restA(st)
	// evcc's charger status and a current feed trail the car's own state by up to a poll: the
	// car only charges again once it was seen idle after finishing
	charging := st.Charging || (measuredA > finishedDrawA && !stale)
	if !charging {
		l.idleSeen = true
	}
	switch {
	case !st.Connected:
		m.clearFinishedLocked(l, st, "unplugged")
	case charging && l.idleSeen:
		m.clearFinishedLocked(l, st, "it charges")
	case m.elsewhereLocked(l.name):
		m.clearFinishedLocked(l, st, "it is on another charger")
	case l.finishedAt > 0 && lowerLimit(st) > l.finishedAt:
		// a raised limit, not a falling SoC: the SoC drifting down overnight is not the car asking
		m.clearFinishedLocked(l, st, fmt.Sprintf("its limit was raised to %d %%", lowerLimit(st)))
	}
}

// finishByLimitLocked is the backup: called when the controller stands a loadpoint down
// (offered current, drew nothing), it finishes a car that is at its limit
func (m *Manager) finishByLimitLocked(l *managedLp, st LpState, c LpConfig) {
	if l.finished != "" || m.elsewhereLocked(l.name) {
		return
	}
	if c.StateTopic != "" {
		if _, ok := m.stateText(c.StateTopic); ok {
			return // the car's own state decides
		}
	}
	if lim := lowerLimit(st); lim > 0 && st.Soc >= float64(lim) {
		m.setFinishedLocked(l, st, fmt.Sprintf("it stopped drawing at its %d %% limit", lim), lim)
	}
}
