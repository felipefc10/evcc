package plugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/homeassistant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNumber is a number entity whose max lags until it is refreshed, as Tesla Fleet's does
type fakeNumber struct {
	mu              sync.Mutex
	max, fresh, set float64
	calls           []string
}

func (f *fakeNumber) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/api/states/number.car_current":
		fmt.Fprintf(w, `{"entity_id":"number.car_current","state":"%g","attributes":{"min":5,"max":%g}}`, f.set, f.max)
		return
	case "/api/services/homeassistant/update_entity":
		f.max = f.fresh
	case "/api/services/number/set_value":
		v := body["value"].(float64)
		if v > f.max {
			http.Error(w, "out of range", http.StatusBadRequest)
			return
		}
		f.set = v
	default:
		http.NotFound(w, r)
		return
	}
	f.calls = append(f.calls, r.URL.Path)
	w.Write([]byte("[]"))
}

func newNumber(t *testing.T, f *fakeNumber) func(int64) error {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	conn, err := homeassistant.NewConnection(util.NewLogger("test"), srv.URL, "", false)
	require.NoError(t, err)
	conn.Client.Transport = http.DefaultTransport // no auth against the fake
	set, err := (&HomeAssistant{conn: conn, entity: "number.car_current"}).IntSetter("maxcurrent")
	require.NoError(t, err)
	return set
}

func TestHomeAssistantNumberWithinMax(t *testing.T) {
	f := &fakeNumber{max: 16, fresh: 32}
	require.NoError(t, newNumber(t, f)(10))
	assert.Equal(t, 10.0, f.set)
	assert.Equal(t, []string{"/api/services/number/set_value"}, f.calls, "no refresh while within the max")
}

func TestHomeAssistantNumberRefreshesAStaleMax(t *testing.T) {
	f := &fakeNumber{max: 16, fresh: 32}
	require.NoError(t, newNumber(t, f)(28))
	assert.Equal(t, 28.0, f.set)
	assert.Equal(t, []string{"/api/services/homeassistant/update_entity", "/api/services/number/set_value"}, f.calls)
}

func TestHomeAssistantNumberCapsAtTheRefreshedMax(t *testing.T) {
	// the car sees a lower pilot than asked: set what it accepts instead of failing every cycle
	f := &fakeNumber{max: 16, fresh: 20}
	require.NoError(t, newNumber(t, f)(28))
	assert.Equal(t, 20.0, f.set)
}
