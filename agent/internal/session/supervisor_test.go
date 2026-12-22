package session

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePlatform hands out in-memory helpers whose stdout the test writes to.
type fakePlatform struct {
	mu       sync.Mutex
	targets  []target
	spawnErr error
	writers  map[string]*io.PipeWriter
}

func (f *fakePlatform) desired() ([]target, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]target(nil), f.targets...), nil
}

func (f *fakePlatform) spawn(t target) (*proc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.spawnErr != nil {
		return nil, f.spawnErr
	}
	r, w := io.Pipe()
	f.writers[t.Key] = w
	return &proc{Stdout: r, Kill: func() { w.Close() }, Wait: func() {}}, nil
}

// validator accepts only PID 100, standing in for "in this session".
func (f *fakePlatform) validator(target) func(uint32) bool {
	return func(pid uint32) bool { return pid == 100 }
}

func (f *fakePlatform) close() {}

func (f *fakePlatform) writer(key string) *io.PipeWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writers[key]
}

type counts struct {
	desired                       atomic.Int64
	spawnFailed, exited, rejected atomic.Int64
}

func newTestSupervisor(plat *fakePlatform) (*Supervisor, *Hub, *counts) {
	c := &counts{}
	c.desired.Store(-1)
	hub := NewHub()
	s := &Supervisor{hub: hub, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), plat: plat,
		now: time.Now, states: make(map[string]*helperState)}
	s.WithObserver(Observer{
		Desired:        func(n int) { c.desired.Store(int64(n)) },
		SpawnFailed:    func() { c.spawnFailed.Add(1) },
		Exited:         func() { c.exited.Add(1) },
		SampleRejected: func() { c.rejected.Add(1) },
	})
	return s, hub, c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestObserverSeparatesFailureModes checks each health signal fires for its
// own cause, since together they are how a missing helper gets diagnosed.
func TestObserverSeparatesFailureModes(t *testing.T) {
	plat := &fakePlatform{targets: []target{{Key: "session-1", ID: 1}}, writers: map[string]*io.PipeWriter{}}
	s, hub, c := newTestSupervisor(plat)

	s.reconcile()
	if got := c.desired.Load(); got != 1 {
		t.Fatalf("desired = %d, want 1", got)
	}
	w := plat.writer("session-1")
	if w == nil {
		t.Fatal("helper was not spawned")
	}

	// A sample for a PID outside the session is rejected and never reaches the hub.
	w.Write(EncodeLine(Sample{PID: 999}))
	// A valid one is delivered.
	w.Write(EncodeLine(Sample{PID: 100}))
	waitFor(t, "valid sample in hub", func() bool { return hub.Connected() == 1 })
	if got := c.rejected.Load(); got != 1 {
		t.Errorf("rejected = %d, want 1", got)
	}

	// The helper exiting is counted once and removes it from the hub.
	w.Close()
	waitFor(t, "helper exit", func() bool { return c.exited.Load() == 1 })
	if hub.Connected() != 0 {
		t.Errorf("hub still reports a helper after exit")
	}

	// The session going away (disconnect/logoff) drops desired to 0.
	plat.mu.Lock()
	plat.targets = nil
	plat.mu.Unlock()
	s.reconcile()
	if got := c.desired.Load(); got != 0 {
		t.Errorf("desired after session left = %d, want 0", got)
	}
	if got := c.spawnFailed.Load(); got != 0 {
		t.Errorf("spawnFailed = %d, want 0", got)
	}
	s.shutdown()
}

func TestObserverCountsSpawnFailures(t *testing.T) {
	plat := &fakePlatform{targets: []target{{Key: "session-1", ID: 1}}, writers: map[string]*io.PipeWriter{},
		spawnErr: errors.New("CreateProcessAsUser: access denied")}
	s, _, c := newTestSupervisor(plat)

	s.reconcile()
	if got := c.spawnFailed.Load(); got != 1 {
		t.Errorf("spawnFailed = %d, want 1", got)
	}
	if got := c.desired.Load(); got != 1 {
		t.Errorf("desired = %d, want 1 (the session still wants a helper)", got)
	}
	if s.disabled {
		t.Error("an ordinary spawn failure must not disable the supervisor")
	}

	// A privilege failure disables the supervisor and is not counted as a
	// spawn failure: it is a console/test-mode condition, not a fleet fault.
	plat.mu.Lock()
	plat.spawnErr = errNoPrivilege
	plat.mu.Unlock()
	s.states = make(map[string]*helperState) // skip the respawn back-off
	s.reconcile()
	if !s.disabled {
		t.Error("privilege failure should disable the supervisor")
	}
	if got := c.spawnFailed.Load(); got != 1 {
		t.Errorf("spawnFailed after privilege error = %d, want still 1", got)
	}
	s.shutdown()
}
