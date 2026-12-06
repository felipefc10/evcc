package supercharge

import (
	"encoding/json"
	"testing"
)

func TestBreakerPublishesEveryStepAndStopsOnce(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.UpdateConfig([]byte(`{"breakerTopic": " house/breaker "}`)); err != nil {
		t.Fatal(err)
	}
	p := &pubLog{}
	m.SetPublisher(p.pub)

	tel := Telemetry{Phase: PhaseBurst, VaKVA: 5.2614, TiS: 12.34, Closeness: 0.1234}
	m.mu.Lock()
	m.publishBreakerLocked(&Sample{OK: true}, tel)
	m.breakerStoppedLocked()
	m.mu.Unlock()

	if len(p.msgs) != 2 || p.msgs[0][0] != "house/breaker" || p.msgs[1][0] != "house/breaker" {
		t.Fatalf("published %v, want two messages on the trimmed topic", p.msgs)
	}
	var got breakerMsg
	if err := json.Unmarshal([]byte(p.msgs[0][1]), &got); err != nil {
		t.Fatal(err)
	}
	s := DefaultSettings()
	want := breakerMsg{Running: true, OK: true, KVA: 5.261, TiS: 12.3, Phase: PhaseBurst,
		BumpKVA: s.BumpKVA, MarginS: s.MarginS}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if p.msgs[1][1] != `{"running":false,"ok":false,"kva":0,"tiS":0,"phase":"","supercharge":false,"bumpKva":0,"marginS":0}` {
		t.Fatalf("stop message %s", p.msgs[1][1])
	}
}

func TestBreakerNothingWithoutTopic(t *testing.T) {
	m := newTestManager(t)
	p := &pubLog{}
	m.SetPublisher(p.pub)
	m.mu.Lock()
	m.publishBreakerLocked(&Sample{OK: true}, Telemetry{})
	m.breakerStoppedLocked()
	m.mu.Unlock()
	if len(p.msgs) != 0 {
		t.Fatalf("published %v without a topic", p.msgs)
	}
}

func TestLearnerForgetDropsThePendingStep(t *testing.T) {
	l := NewLearner()
	l.Command("k", 0, 0.2, 30, "")
	l.Forget("k")
	l.Observe("k", 20, 20) // a car that started 20 s later teaches nothing
	if n := len(l.bags["k"].LatsUp); n != 0 {
		t.Fatalf("raise delay samples %d, want 0", n)
	}
}

func TestBreakerTopicChangeStopsTheOldTopic(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.UpdateConfig([]byte(`{"breakerTopic": "old"}`)); err != nil {
		t.Fatal(err)
	}
	p := &pubLog{}
	m.SetPublisher(p.pub)
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()
	if _, err := m.UpdateConfig([]byte(`{"breakerTopic": "new"}`)); err != nil {
		t.Fatal(err)
	}
	if len(p.msgs) != 1 || p.msgs[0][0] != "old" {
		t.Fatalf("published %v, want one stop message on the old topic", p.msgs)
	}
}

func TestStartingCarTeachesNoRaiseDelay(t *testing.T) {
	m := newTestManager(t)
	key := LearnKey("lp", "car")
	m.learner.Command(key, 0, 10, 20, "") // a step pending from before
	m.mu.Lock()
	m.learnCommandLocked(key, 1, 0.3, 30, "") // raise sent while the car restarts
	m.learnCommandLocked(key, 2, 12, 20, "")  // a real step
	m.mu.Unlock()
	m.learner.Observe(key, 3, 15)
	if n := len(m.learner.bags[key].LatsUp); n != 1 {
		t.Fatalf("raise delay samples %d, want 1 (the real step only)", n)
	}
	m.learner.Forget(key)
	m.mu.Lock()
	m.learnCommandLocked(key, 10, 0.3, 30, "")
	m.mu.Unlock()
	m.learner.Observe(key, 30, 25) // the restarted car draws 20 s later
	if n := len(m.learner.bags[key].LatsUp); n != 1 {
		t.Fatalf("raise delay samples %d, want still 1", n)
	}
}
