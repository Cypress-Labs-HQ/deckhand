package broker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/actions/scaleset"

	"github.com/roark-dev/deckhand/internal/bus"
	"github.com/roark-dev/deckhand/internal/config"
	"github.com/roark-dev/deckhand/internal/ghrest"
	"github.com/roark-dev/deckhand/internal/slots"
)

// Classic mode: every slot is one ephemeral JIT-configured classic
// self-hosted runner. There is no scale set and no message session — GitHub
// hands a queued job to any online idle runner whose labels match, so several
// machines can serve one label and an offline machine is simply skipped.
// Slots, containers, caches and pinning are shared with scale-set mode; only
// registration and job discovery differ:
//
//   - registration: generate-jitconfig per runner (classicRunners adapts the
//     REST API to runnerAPI so spawn/cull/zombie/stop paths are reused);
//   - job start/finish: read from the runner's own log lines, since no
//     listener reports them;
//   - recycle: a JIT runner exits after one job; the slot is reaped at once
//     and the converge loop registers a fresh one.

// classicAPI is the REST slice classic mode needs. *ghrest.Client satisfies
// it; tests inject a fake.
type classicAPI interface {
	GenerateJITConfig(ctx context.Context, req ghrest.JITRequest) (*ghrest.JITConfig, error)
	ListRunners(ctx context.Context) ([]ghrest.Runner, error)
	RunnerByName(ctx context.Context, name string) (*ghrest.Runner, error)
	DeleteRunner(ctx context.Context, id int64) error
}

// defaultRunnerGroupID is GitHub's ID for the "Default" runner group (the
// only group a repo-level runner can join).
const defaultRunnerGroupID = 1

// classicRunners adapts classicAPI to runnerAPI.
type classicRunners struct {
	api    classicAPI
	labels []string
}

func (c classicRunners) GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	jit, err := c.api.GenerateJITConfig(ctx, ghrest.JITRequest{
		Name:          s.Name,
		RunnerGroupID: defaultRunnerGroupID,
		Labels:        c.labels,
		WorkFolder:    s.WorkFolder,
	})
	if err != nil {
		return nil, err
	}
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: int(jit.RunnerID), Name: s.Name},
		EncodedJITConfig: jit.EncodedJITConfig,
	}, nil
}

// GetRunnerByName keeps the scaleset contract: (nil, nil) when absent.
func (c classicRunners) GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error) {
	r, err := c.api.RunnerByName(ctx, name)
	if err != nil || r == nil {
		return nil, err
	}
	return &scaleset.RunnerReference{ID: int(r.ID), Name: r.Name}, nil
}

func (c classicRunners) RemoveRunner(ctx context.Context, id int64) error {
	return c.api.DeleteRunner(ctx, id)
}

// newClassicBroker wires a classic-mode broker (the unit-test seam).
func newClassicBroker(cfg *config.Config, paths config.Paths, logger *slog.Logger, eventBus *bus.Bus, provider containerProvider, api classicAPI) *Broker {
	b := newBroker(cfg, paths, logger, eventBus, provider, nil, false)
	b.gh = classicRunners{api: api, labels: cfg.Classic.Labels}
	b.ss = nil
	b.classic = api
	return b
}

// runClassic replaces the scale-set session loop: converge slots onto
// registered runners, detect job starts, and clean this machine's stale
// registrations once GitHub answers.
func (b *Broker) runClassic(ctx context.Context) error {
	b.reconcile(ctx)
	go b.sweeper(ctx)
	go b.dockerMonitor(ctx)
	go b.resourceSampler(ctx)
	go b.watchdog(ctx)

	b.event(bus.Info, -1, fmt.Sprintf("classic runners %q for labels [%s] on %s",
		b.cfg.Classic.NamePrefix+"-s*", strings.Join(b.cfg.Classic.Labels, ", "), b.cfg.GitHub.URL))
	tick := time.NewTicker(b.tm.classicEvery)
	defer tick.Stop()
	cleaned := false
	var lastCleanup time.Time
	for {
		// Stale cleanup waits for docker: only then does reconcile know
		// which runners are ours and alive (tracked names are never stale).
		if !cleaned && !b.isDockerDown() && time.Since(lastCleanup) >= b.tm.cleanupRetry {
			lastCleanup = time.Now()
			if err := b.cleanupStaleRunners(ctx); err != nil {
				b.setState(Degraded)
				b.event(bus.Warn, -1, fmt.Sprintf("stale runner cleanup failed: %v — retrying", err))
			} else {
				cleaned = true
				b.mu.Lock()
				b.sessionAt = time.Now() // "connected" age in the dash
				b.mu.Unlock()
				b.setState(Active)
			}
		}
		b.classicConverge(ctx)
		b.detectClassicJobs(ctx)
		select {
		case <-ctx.Done():
			b.setState(Stopped)
			return nil
		case <-tick.C:
		case <-b.kick:
		}
	}
}

// classicConverge keeps every usable slot registered as an idle runner (each
// one is what GitHub routes jobs to), or — paused, draining or docker-down —
// deregisters idle runners so GitHub routes queued jobs to other machines.
// Running jobs are never touched.
func (b *Broker) classicConverge(ctx context.Context) {
	b.retryErroredSlots()
	b.mu.Lock()
	blocked := b.paused || b.draining || b.dockerDown
	b.mu.Unlock()
	if blocked {
		b.classicCull(ctx, b.slots.IdleRunners(), "idle (not taking jobs)")
	} else {
		for b.slots.FreeCount() > 0 {
			if !b.spawnOne(ctx) {
				break
			}
		}
	}
	b.classicCull(ctx, b.slots.DrainingReady(), "drained")
}

// classicCull retires jobless runners registration-FIRST: GitHub refuses to
// delete a runner that has a job assigned, which closes the race between
// "looks idle locally" and "GitHub just handed it a job".
func (b *Broker) classicCull(ctx context.Context, list []slots.Slot, reason string) {
	for _, s := range list {
		hasWorker, err := b.provider.HasWorker(ctx, s.ContainerID)
		if hasWorker || err != nil {
			continue
		}
		ref, err := b.gh.GetRunnerByName(ctx, s.RunnerName)
		if err != nil {
			continue // probe failure ≠ permission to kill
		}
		if ref != nil {
			if err := b.gh.RemoveRunner(ctx, int64(ref.ID)); err != nil {
				continue // busy on GitHub (or unreachable): leave it
			}
		}
		if err := b.provider.Remove(ctx, s.ContainerID); err != nil {
			b.event(bus.Warn, s.Index, fmt.Sprintf("cull failed: %v", err))
			continue
		}
		if b.slots.Free(s.Index, s.RunnerName) {
			b.event(bus.Info, s.Index, fmt.Sprintf("deregistered %s runner %s", reason, s.RunnerName))
		}
	}
}

// staleName matches exactly the names this instance mints:
// <prefix>-s<slot>-<8 hex>. Anything else — other people's runners, a
// longer prefix that starts the same, hand-registered runners — never
// matches.
func (b *Broker) staleName() *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(b.cfg.Classic.NamePrefix) + `-s[0-9]+-[0-9a-f]{8}$`)
}

// cleanupStaleRunners deletes this instance's leftover registrations:
// offline, not busy, named by our prefix, and not tracked by a local slot.
func (b *Broker) cleanupStaleRunners(ctx context.Context) error {
	list, err := b.classic.ListRunners(ctx)
	if err != nil {
		return err
	}
	tracked := map[string]bool{}
	for _, s := range b.slots.Snapshot() {
		if s.RunnerName != "" {
			tracked[s.RunnerName] = true
		}
	}
	re := b.staleName()
	var errs []error
	removed := 0
	for _, r := range list {
		if !re.MatchString(r.Name) || r.Status != "offline" || r.Busy || tracked[r.Name] {
			continue
		}
		if err := b.classic.DeleteRunner(ctx, r.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	if removed > 0 {
		b.event(bus.Action, -1, fmt.Sprintf("removed %d stale offline runner registration(s) named %s-s*", removed, b.cfg.Classic.NamePrefix))
	}
	return errors.Join(errs...)
}

var (
	classicJobStartRe  = regexp.MustCompile(`Running job: (.+)`)
	classicJobResultRe = regexp.MustCompile(`completed with result: (\w+)`)
)

// detectClassicJobs marks Ready slots whose runner has picked up a job (the
// runner logs "Running job: <name>") as Running, for status and the dash.
func (b *Broker) detectClassicJobs(ctx context.Context) {
	for _, s := range b.slots.IdleRunners() {
		logs, err := b.provider.LogsTail(ctx, s.ContainerID, 50)
		if err != nil {
			continue
		}
		m := classicJobStartRe.FindAllStringSubmatch(logs, -1)
		if m == nil {
			continue
		}
		info := &slots.Job{
			Repo:        b.classicRepo(),
			DisplayName: bus.Sanitize(strings.TrimSpace(m[len(m)-1][1])),
			StartedAt:   time.Now(),
		}
		if b.slots.Mutate(s.RunnerName, func(sl *slots.Slot) {
			if sl.State == slots.Ready {
				sl.State = slots.Running
				sl.Job = info
				sl.Since = time.Now()
			}
		}) {
			b.event(bus.Info, s.Index, fmt.Sprintf("job started: %s (%s)", info.DisplayName, info.Repo))
		}
	}
}

// classicRepo is owner/repo for a repo URL ("" for an org URL, where the
// runner's log does not say which repo the job came from).
func (b *Broker) classicRepo() string {
	path := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(b.cfg.GitHub.URL, "https://"), "http://"), "/")
	parts := strings.Split(path, "/")
	if len(parts) == 3 {
		return parts[1] + "/" + strings.TrimSuffix(parts[2], ".git")
	}
	return ""
}

// reapClassic accounts for and recycles an exited classic runner. No
// JobCompleted message exists in this mode, so the runner's own log is the
// record: "completed with result: X" decides ok vs failed; a job that
// started but never reported a result (OOM, crash) is a failure; no job at
// all is a routine recycle.
func (b *Broker) reapClassic(ctx context.Context, index int, runnerName, containerID string, exitCode int64) {
	if !b.ownsSlot(index, runnerName) {
		return
	}
	s, _ := b.slots.Get(index)
	logs, _ := b.provider.LogsTail(ctx, containerID, 200)
	var result string
	if m := classicJobResultRe.FindAllStringSubmatch(logs, -1); m != nil {
		result = m[len(m)-1][1]
	}
	startedJob := s.State == slots.Running || classicJobStartRe.MatchString(logs)

	_ = b.provider.Remove(ctx, containerID)
	// A JIT runner deregisters itself after its job; one that exits without
	// a job may linger as an offline registration.
	b.removeRunnerRegistration(ctx, runnerName)
	if !b.slots.Free(index, runnerName) {
		return
	}
	if s.Job != nil && !s.Job.StartedAt.IsZero() {
		b.recordDuration(time.Since(s.Job.StartedAt).Milliseconds())
	}
	name := "job"
	if s.Job != nil {
		name = s.Job.DisplayName
	}
	switch {
	case strings.EqualFold(result, "succeeded"):
		b.counters.completed.Add(1)
		b.event(bus.Info, index, fmt.Sprintf("job succeeded: %s", name))
	case result != "":
		b.counters.failed.Add(1)
		b.event(bus.Info, index, fmt.Sprintf("job %s: %s", bus.Sanitize(strings.ToLower(result)), name))
	case startedJob:
		b.counters.failed.Add(1)
		msg := fmt.Sprintf("runner %s exited (code %d) mid-job without a result", runnerName, exitCode)
		if exitCode == 137 {
			msg += " — killed (OOM?)"
		}
		b.event(bus.Error, index, msg)
		if logs != "" {
			b.event(bus.Error, index, "last output: "+tailLines(logs, 5))
		}
	case exitCode == 0:
		b.event(bus.Info, index, fmt.Sprintf("idle runner %s exited — recycled", runnerName))
	default:
		b.event(bus.Warn, index, fmt.Sprintf("idle runner %s exited (code %d) with no job — recycled", runnerName, exitCode))
	}
	b.poke()
}
