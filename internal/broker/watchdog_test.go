package broker

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/roark-dev/deckhand/internal/slots"
)

// watchdogBroker is a scale-set broker with a live (fake) session whose
// cancel is observable, and GitHub-side stats under test control.
func watchdogBroker(t *testing.T, slotCount int) (*Broker, *fakeGH, *fakeProvider, func() bool) {
	t.Helper()
	b, gh, prov := testBroker(t, slotCount, 0)
	b.cfg.Watchdog.After = 30 * time.Millisecond
	var cancelled atomic.Bool
	b.mu.Lock()
	b.sessionCancel = func() { cancelled.Store(true) }
	b.mu.Unlock()
	return b, gh, prov, cancelled.Load
}

func setAssigned(gh *fakeGH, n int) {
	gh.mu.Lock()
	defer gh.mu.Unlock()
	gh.stats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: n}
}

// runWatchdogFor drives watchdogOnce across more than the threshold.
func runWatchdogFor(b *Broker, st *watchdogState, d time.Duration) {
	deadline := time.Now().Add(d)
	for {
		b.watchdogOnce(context.Background(), st)
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWatchdogRefreshesStarvedSession(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 4)
	setAssigned(gh, 4) // GitHub: 4 jobs assigned to us; we run none
	st := newWatchdogState()
	runWatchdogFor(b, st, 60*time.Millisecond)

	if !cancelled() {
		t.Fatal("starved session was not refreshed")
	}
	s := b.Status()
	if s.Counters.SessionRefreshes != 1 {
		t.Fatalf("session refreshes = %d, want 1", s.Counters.SessionRefreshes)
	}
	if !strings.Contains(s.Broker.WatchdogNote, "session refreshed: assigned jobs not received") ||
		!strings.Contains(s.Broker.WatchdogNote, "4 assigned") {
		t.Fatalf("watchdog note = %q", s.Broker.WatchdogNote)
	}
}

func TestWatchdogWaitsForThreshold(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 4)
	b.cfg.Watchdog.After = time.Hour
	setAssigned(gh, 2)
	runWatchdogFor(b, newWatchdogState(), 30*time.Millisecond)
	if cancelled() {
		t.Fatal("refreshed before the threshold elapsed")
	}
}

func TestWatchdogResetsWhenRunnersCatchUp(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 4)
	setAssigned(gh, 2)
	st := newWatchdogState()
	b.watchdogOnce(context.Background(), st)
	// The listener catches up: runners now cover the assigned jobs.
	desire(t, b, 2)
	runWatchdogFor(b, st, 60*time.Millisecond)
	if cancelled() {
		t.Fatal("refreshed a session whose runners cover the assigned jobs")
	}
	if !st.starvedSince.IsZero() {
		t.Fatal("starved timer not reset after recovery")
	}
}

// A failed or empty stats probe is no evidence of a stuck session.
func TestWatchdogIgnoresProbeFailureAndMissingStats(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 4)
	gh.mu.Lock()
	gh.statsErr = errors.New("502")
	gh.mu.Unlock()
	runWatchdogFor(b, newWatchdogState(), 60*time.Millisecond)

	gh.mu.Lock()
	gh.statsErr = nil
	gh.stats = nil
	gh.mu.Unlock()
	runWatchdogFor(b, newWatchdogState(), 60*time.Millisecond)
	if cancelled() {
		t.Fatal("refreshed on a failed/empty probe")
	}
}

// No free slot means deckhand could not run more anyway (all busy or
// errored) — a session refresh would not help.
func TestWatchdogNeedsFreeCapacity(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 1)
	b.slots.MutateIndex(0, func(s *slots.Slot) { s.State = slots.Errored; s.Since = time.Now() })
	b.tm.erroredCooldown = time.Hour
	setAssigned(gh, 3)
	runWatchdogFor(b, newWatchdogState(), 60*time.Millisecond)
	if cancelled() {
		t.Fatal("refreshed with no free capacity")
	}
}

func TestWatchdogSkipsWhenDockerDownOrNoSession(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 2)
	setAssigned(gh, 2)
	b.mu.Lock()
	b.dockerDown = true
	b.mu.Unlock()
	runWatchdogFor(b, newWatchdogState(), 60*time.Millisecond)
	if cancelled() {
		t.Fatal("refreshed while docker is down")
	}

	b2, gh2, _ := testBroker(t, 2, 0) // no session at all
	b2.cfg.Watchdog.After = 10 * time.Millisecond
	setAssigned(gh2, 2)
	runWatchdogFor(b2, newWatchdogState(), 40*time.Millisecond)
	if b2.Status().Counters.SessionRefreshes != 0 {
		t.Fatal("refresh counted without a session")
	}
}

func TestWatchdogDisabled(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 2)
	b.cfg.Watchdog.Disabled = true
	setAssigned(gh, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	b.watchdog(ctx) // returns immediately when disabled
	if cancelled() {
		t.Fatal("disabled watchdog acted")
	}
}

func TestWatchdogLoopRuns(t *testing.T) {
	b, gh, _, cancelled := watchdogBroker(t, 2)
	setAssigned(gh, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.watchdog(ctx)
	waitFor(t, "loop refresh", cancelled)
}

// The refresh flag makes runSession report WHY the session ended.
func TestRefreshMarksSessionEndReason(t *testing.T) {
	b, gh, _, _ := watchdogBroker(t, 2)
	setAssigned(gh, 2)
	runWatchdogFor(b, newWatchdogState(), 60*time.Millisecond)
	if !b.takeRefreshed() {
		t.Fatal("refresh not flagged for the session loop")
	}
	if b.takeRefreshed() {
		t.Fatal("refresh flag not consumed")
	}
}

// Classic: a runner registered but offline on GitHub past the threshold
// (machine can't reach GitHub) is warned about once.
func TestClassicWatchdogWarnsOfflineRunner(t *testing.T) {
	b, api, _ := testClassicBroker(t, 2)
	b.cfg.Watchdog.After = 10 * time.Millisecond
	b.classicConverge(context.Background())
	offline := slotByIndex(t, b, 0).RunnerName
	online := slotByIndex(t, b, 1).RunnerName
	api.mu.Lock()
	for id, r := range api.runners {
		if r.Name == online {
			r.Status = "online"
			api.runners[id] = r
		}
	}
	api.mu.Unlock()
	time.Sleep(15 * time.Millisecond)

	st := newWatchdogState()
	b.watchdogOnce(context.Background(), st)
	b.watchdogOnce(context.Background(), st)

	note := b.Status().Broker.WatchdogNote
	if !strings.Contains(note, offline) || !strings.Contains(note, "offline on GitHub") || strings.Contains(note, online) {
		t.Fatalf("note = %q", note)
	}
	warns := 0
	for _, ev := range b.bus.Recent() {
		if strings.Contains(ev.Msg, "offline on GitHub") {
			warns++
		}
	}
	if warns != 1 {
		t.Fatalf("offline warnings = %d, want exactly 1 (no repeat per tick)", warns)
	}
}

func TestClassicWatchdogIgnoresYoungAndUnknownRunners(t *testing.T) {
	b, api, _ := testClassicBroker(t, 1)
	b.cfg.Watchdog.After = time.Hour // runner is far younger than this
	b.classicConverge(context.Background())
	b.watchdogOnce(context.Background(), newWatchdogState())
	if b.Status().Broker.WatchdogNote != "" {
		t.Fatal("warned about a freshly registered runner")
	}
	b.cfg.Watchdog.After = time.Nanosecond
	api.mu.Lock()
	api.listErr = errors.New("boom")
	api.mu.Unlock()
	b.watchdogOnce(context.Background(), newWatchdogState())
	if b.Status().Broker.WatchdogNote != "" {
		t.Fatal("warned on a failed lookup")
	}
}
