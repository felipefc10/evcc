package plugin

import (
	"fmt"
	"net/url"
)

var _ IntSetter = (*HomeAssistant)(nil)

// IntSetter sets a number entity. Home Assistant refuses a value above the entity's max, and some
// integrations report a max that lags (Tesla Fleet's follows the pilot the car sees and is polled
// rarely), so a car would keep its old current while evcc retries every cycle. Asked for more than
// the max, the entity is refreshed once, and the value is capped at the max it then reports.
func (p *HomeAssistant) IntSetter(param string) (func(int64) error, error) {
	return func(v int64) error {
		if limit, ok := p.numberMax(); ok && float64(v) > limit {
			if err := p.conn.CallService("homeassistant", "update_entity", map[string]any{"entity_id": p.entity}); err != nil {
				return fmt.Errorf("refresh %s: %w", p.entity, err)
			}
			if limit, ok = p.numberMax(); ok && float64(v) > limit {
				v = int64(limit)
			}
		}
		return p.conn.CallNumberService(p.entity, v)
	}, nil
}

// numberMax returns the entity's max attribute, false when it has none
func (p *HomeAssistant) numberMax() (float64, bool) {
	var res struct {
		Attributes struct {
			Max *float64 `json:"max"`
		} `json:"attributes"`
	}
	uri := fmt.Sprintf("%s/api/states/%s", p.conn.URI(), url.PathEscape(p.entity))
	if err := p.conn.GetJSON(uri, &res); err != nil || res.Attributes.Max == nil {
		return 0, false
	}
	return *res.Attributes.Max, true
}
