package supercharge

import (
	"encoding/json"
)

// Breaker data for an outside alarm (Config.BreakerTopic). While load management runs it reads
// the meter every second, and its counter follows the meter's own: an alarm fed by a slower
// sensor misses the short dips under the line that reset the counter and rings falsely.
// One non-retained JSON message per step; {"running":false} once when it stops reading.

type breakerMsg struct {
	Running     bool    `json:"running"`
	OK          bool    `json:"ok"`          // the meter answered this step
	KVA         float64 `json:"kva"`         // apparent power of the house
	TiS         float64 `json:"tiS"`         // the meter's counter above the line, s
	Phase       Phase   `json:"phase"`       // base, burst, ...
	Supercharge bool    `json:"supercharge"` // a burst may run
	BumpKVA     float64 `json:"bumpKva"`     // surge a burst keeps room for
	MarginS     float64 `json:"marginS"`     // seconds a burst keeps to spare
}

func (m *Manager) publishBreakerLocked(sm *Sample, tel Telemetry) {
	s := &m.cfg.Settings
	m.sendBreakerLocked(breakerMsg{
		Running:     true,
		OK:          sm.OK,
		KVA:         round(tel.VaKVA, 3),
		TiS:         round(tel.TiS, 1),
		Phase:       tel.Phase,
		Supercharge: s.AnySupercharge() && m.stoodDown == "",
		BumpKVA:     s.BumpKVA,
		MarginS:     s.MarginS,
	})
}

// breakerStoppedLocked tells the alarm that no more readings come on the configured topic:
// it takes its own again
func (m *Manager) breakerStoppedLocked() {
	m.sendBreakerLocked(breakerMsg{})
}

func (m *Manager) sendBreakerLocked(msg breakerMsg) {
	if m.cfg.BreakerTopic == "" || m.mqttPub == nil {
		return
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	m.mqttPub(m.cfg.BreakerTopic, string(raw))
}
