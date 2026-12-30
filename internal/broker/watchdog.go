package broker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/roark-dev/deckhand/internal/bus"
	"github.com/roark-dev/deckhand/internal/slots"
)

// The watchdog catches GitHub and deckhand silently disagreeing.
//
// Scale-set mode: a message session can wedge — the long-poll returns
// nothing (or never returns) while GitHub has jobs assigned to the scale set
// — and the in-session statistics go stale with it. The watchdog reads the
// scale set's statistics out of band; when GitHub reports more assigned jobs
// than deckhand has live runners, with free slots to run them, for longer
// than watchdog.after, it re-creates the message session. The fresh session's
// initial statistics carry the assigned count, so the scaler spawns for those
// jobs. Containers are never touched: running jobs keep running.
//
// Classic mode has no session to wedge; the analogous failure is a runner
// registered on GitHub but never coming online (the machine can't reach
// GitHub), which the watchdog reports once per runner.

// errSessionRefreshed marks a session the watchdog deliberately ended.
var errSessionRefreshed = errors.New("session refreshed by watchdog: assigned jobs not received")

type watchdogState struct {
	starvedSince time.Time       // scale-set: first tick of the current disagreement
	warned       map[string]bool // classic: runners already reported offline
}

func newWatchdogState() *watchdogState {
	return &watchdogState{warned: map[string]bool{}}
}

func (b *Broker) watchdog(ctx context.Context) {
	if b.cfg.Watchdog.Disabled {
		return
	}
	tick := time.NewTicker(b.tm.watchdogEvery)
	defer tick.Stop()
	st := newWatchdogState()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b.watchdogOnce(ctx, st)
	}
}

func (b *Broker) watchdogOnce(ctx context.Context, st *watchdogState) {
	if b.cfg.IsClassic() {
		b.checkClassicOffline(ctx, st)
		return
	}
	b.checkSession(ctx, st)
}

func (b *Broker) checkSession(ctx context.Context, st *watchdogState) {
	b.mu.Lock()
	cancel := b.sessionCancel
	dockerDown := b.dockerDown
	b.mu.Unlock()
	if cancel == nil || dockerDown {
		st.starvedSince = time.Time{} // no session to refresh, or we can't run jobs anyway
		return
	}
	ss, err := b.ss.GetRunnerScaleSetByID(ctx, b.scaleSetID())
	if err != nil || ss == nil || ss.Statistics == nil {
		return // a failed probe is no evidence either way
	}
	assigned := ss.Statistics.TotalAssignedJobs
	live := b.slots.Live()
	if assigned <= live || b.slots.FreeCount() == 0 {
		st.starvedSince = time.Time{}
		return
	}
	if st.starvedSince.IsZero() {
		st.starvedSince = time.Now()
		return
	}
	after := b.cfg.Watchdog.AfterOrDefault()
	if time.Since(st.starvedSince) < after {
		return
	}
	st.starvedSince = time.Time{}
	note := fmt.Sprintf("session refreshed: assigned jobs not received (GitHub: %d assigned, live runners here: %d, for over %s)", assigned, live, after)
	b.counters.sessionRefreshes.Add(1)
	b.mu.Lock()
	b.refreshed = true
	b.mu.Unlock()
	b.setWatchdogNote(note)
	b.event(bus.Warn, -1, note)
	cancel()
}

// takeRefreshed reports (and clears) whether the watchdog ended the session.
func (b *Broker) takeRefreshed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.refreshed
	b.refreshed = false
	return r
}

func (b *Broker) checkClassicOffline(ctx context.Context, st *watchdogState) {
	after := b.cfg.Watchdog.AfterOrDefault()
	live := map[string]bool{}
	var due []slots.Slot
	for _, s := range b.slots.Snapshot() {
		if s.RunnerName == "" {
			continue
		}
		live[s.RunnerName] = true
		if s.State == slots.Ready && time.Since(s.Since) >= after && !st.warned[s.RunnerName] {
			due = append(due, s)
		}
	}
	for name := range st.warned {
		if !live[name] {
			delete(st.warned, name)
		}
	}
	if len(due) == 0 {
		return
	}
	// One listing per tick, not one lookup per runner: this shares the
	// user's token budget (gh CLI) with everything else they run.
	list, err := b.classic.ListRunners(ctx)
	if err != nil {
		return // a failed probe is no evidence either way
	}
	status := make(map[string]string, len(list))
	for _, r := range list {
		status[r.Name] = r.Status
	}
	for _, s := range due {
		if status[s.RunnerName] != "offline" {
			continue // online, or gone (the zombie sweep's job)
		}
		st.warned[s.RunnerName] = true
		note := fmt.Sprintf("runner %s registered but offline on GitHub for over %s — jobs go to other machines; check this machine's network", s.RunnerName, after)
		b.setWatchdogNote(note)
		b.event(bus.Warn, s.Index, note)
	}
}

func (b *Broker) setWatchdogNote(note string) {
	b.mu.Lock()
	b.watchdogNote = note
	b.watchdogAt = time.Now()
	b.mu.Unlock()
}
