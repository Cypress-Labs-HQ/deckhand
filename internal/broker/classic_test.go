package broker

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roark-dev/deckhand/internal/bus"
	"github.com/roark-dev/deckhand/internal/config"
	"github.com/roark-dev/deckhand/internal/ghrest"
	"github.com/roark-dev/deckhand/internal/slots"
)

// fakeClassic is an in-memory GitHub self-hosted-runner registry.
type fakeClassic struct {
	mu       sync.Mutex
	runners  map[int64]ghrest.Runner
	nextID   int64
	jitReqs  []ghrest.JITRequest
	deleted  []int64
	jitErr   error
	listErr  error
	busyIDs  map[int64]bool // DeleteRunner refuses these (GitHub 422: runner busy)
	listings int
}

func newFakeClassic() *fakeClassic {
	return &fakeClassic{runners: map[int64]ghrest.Runner{}, nextID: 500, busyIDs: map[int64]bool{}}
}

func (f *fakeClassic) add(name, status string, busy bool) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.runners[f.nextID] = ghrest.Runner{ID: f.nextID, Name: name, Status: status, Busy: busy}
	return f.nextID
}

func (f *fakeClassic) GenerateJITConfig(_ context.Context, req ghrest.JITRequest) (*ghrest.JITConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.jitErr != nil {
		return nil, f.jitErr
	}
	f.jitReqs = append(f.jitReqs, req)
	f.nextID++
	f.runners[f.nextID] = ghrest.Runner{ID: f.nextID, Name: req.Name, Status: "offline"}
	return &ghrest.JITConfig{RunnerID: f.nextID, EncodedJITConfig: "jit-" + req.Name}, nil
}

func (f *fakeClassic) ListRunners(context.Context) ([]ghrest.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listings++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []ghrest.Runner
	for _, r := range f.runners {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeClassic) RunnerByName(_ context.Context, name string) (*ghrest.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	for _, r := range f.runners {
		if r.Name == name {
			return &r, nil
		}
	}
	return nil, nil
}

func (f *fakeClassic) DeleteRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busyIDs[id] {
		return &ghrest.StatusError{Code: http.StatusUnprocessableEntity, Message: "runner is busy"}
	}
	delete(f.runners, id)
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeClassic) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runners {
		out = append(out, r.Name)
	}
	sort.Strings(out)
	return out
}

func (f *fakeClassic) idOf(name string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runners {
		if r.Name == name {
			return r.ID
		}
	}
	return 0
}

func classicConfig(t *testing.T, slotCount int) (*config.Config, config.Paths) {
	t.Helper()
	cfg, paths := testConfig(t, slotCount, 0)
	cfg.Mode = config.ModeClassic
	cfg.ScaleSet = config.ScaleSet{}
	cfg.Classic = &config.Classic{Labels: []string{"bookbuilder", "linux-big"}, NamePrefix: "ben"}
	return cfg, paths
}

func testClassicBroker(t *testing.T, slotCount int) (*Broker, *fakeClassic, *fakeProvider) {
	t.Helper()
	cfg, paths := classicConfig(t, slotCount)
	api := newFakeClassic()
	b, provider := testBrokerWith(t, cfg, paths, func(cfg *config.Config, paths config.Paths, p *fakeProvider) *Broker {
		return newClassicBroker(cfg, paths, slog.New(slog.DiscardHandler), bus.New(), p, api)
	})
	return b, api, provider
}

var classicName = regexp.MustCompile(`^ben-s[0-9]+-[0-9a-f]{8}$`)

func runnerNames(b *Broker) []string {
	var out []string
	for _, s := range b.slots.Snapshot() {
		if s.RunnerName != "" {
			out = append(out, s.RunnerName)
		}
	}
	return out
}

func TestClassicConvergeFillsEverySlot(t *testing.T) {
	b, api, prov := testClassicBroker(t, 3)
	b.classicConverge(context.Background())

	if got := b.slots.Live(); got != 3 {
		t.Fatalf("live = %d, want every slot registered (3)", got)
	}
	if len(api.jitReqs) != 3 {
		t.Fatalf("jit configs minted = %d", len(api.jitReqs))
	}
	for _, req := range api.jitReqs {
		if !classicName.MatchString(req.Name) {
			t.Errorf("runner name %q does not follow <prefix>-s<N>-<rand>", req.Name)
		}
		if strings.Join(req.Labels, ",") != "bookbuilder,linux-big" || req.RunnerGroupID != 1 || req.WorkFolder == "" {
			t.Errorf("jit request = %+v", req)
		}
	}
	prov.mu.Lock()
	n := len(prov.containers)
	prov.mu.Unlock()
	if n != 3 {
		t.Fatalf("containers = %d", n)
	}
	// Converged: a second pass mints nothing.
	b.classicConverge(context.Background())
	if len(api.jitReqs) != 3 {
		t.Fatalf("second converge minted more runners: %d", len(api.jitReqs))
	}
}

func TestClassicJITFailureErrorsSlot(t *testing.T) {
	b, api, _ := testClassicBroker(t, 1)
	api.jitErr = errors.New("github api 403: Resource not accessible")
	b.classicConverge(context.Background())
	if s := slotByIndex(t, b, 0); s.State != slots.Errored || !strings.Contains(s.Err, "403") {
		t.Fatalf("slot = %+v", s)
	}
}

func TestClassicPauseDeregistersIdleRunners(t *testing.T) {
	b, api, prov := testClassicBroker(t, 2)
	b.classicConverge(context.Background())
	names := runnerNames(b)

	b.Pause()
	b.classicConverge(context.Background())

	if got := b.slots.Live(); got != 0 {
		t.Fatalf("live after pause = %d, want 0 (idle runners deregistered so GitHub routes elsewhere)", got)
	}
	for _, n := range names {
		if api.idOf(n) != 0 {
			t.Errorf("runner %s still registered on GitHub after pause", n)
		}
	}
	if len(prov.removedIDs()) != 2 {
		t.Fatalf("removed containers = %v", prov.removedIDs())
	}
	// Paused: nothing respawns.
	b.classicConverge(context.Background())
	if b.slots.Live() != 0 {
		t.Fatal("paused broker respawned runners")
	}
	b.Resume()
	b.classicConverge(context.Background())
	if b.slots.Live() != 2 {
		t.Fatal("resume did not re-register runners")
	}
}

// A runner GitHub refuses to delete (busy: a job was just assigned) must keep
// its container — killing it would fail the job.
func TestClassicCullKeepsRunnerGitHubSaysIsBusy(t *testing.T) {
	b, api, prov := testClassicBroker(t, 1)
	b.classicConverge(context.Background())
	name := runnerNames(b)[0]
	api.mu.Lock()
	api.busyIDs[api.runners[api.nextID].ID] = true
	api.mu.Unlock()
	if api.idOf(name) == 0 {
		t.Fatal("setup: runner not registered")
	}

	b.Drain()
	b.classicConverge(context.Background())

	if len(prov.removedIDs()) != 0 {
		t.Fatalf("container of a GitHub-busy runner was removed: %v", prov.removedIDs())
	}
	if b.slots.Live() != 1 {
		t.Fatal("busy runner's slot was freed")
	}
}

func TestClassicCullNeverKillsOnProbeError(t *testing.T) {
	b, api, prov := testClassicBroker(t, 1)
	b.classicConverge(context.Background())
	prov.mu.Lock()
	prov.workerErr = errors.New("docker top failed")
	prov.mu.Unlock()
	b.Drain()
	b.classicConverge(context.Background())
	if len(prov.removedIDs()) != 0 || len(api.deleted) != 0 {
		t.Fatal("culled a runner whose worker state was unprovable")
	}
}

func TestClassicScaleDownCullsDrainingReady(t *testing.T) {
	b, _, _ := testClassicBroker(t, 3)
	b.classicConverge(context.Background())
	if err := b.Scale(1); err != nil {
		t.Fatal(err)
	}
	b.classicConverge(context.Background())
	if got := b.slots.Live(); got != 1 {
		t.Fatalf("live after scale-down = %d, want 1", got)
	}
}

const (
	logIdle    = "√ Connected to GitHub\n\n2026-01-01 10:00:00Z: Listening for Jobs\n"
	logRunning = logIdle + "2026-01-01 10:00:05Z: Running job: build \x1b[31m(linux)\n"
	logPassed  = logRunning + "2026-01-01 10:01:05Z: Job build (linux) completed with result: Succeeded\n"
	logFailed  = logRunning + "2026-01-01 10:01:05Z: Job build (linux) completed with result: Failed\n"
)

func TestClassicDetectsJobStartFromLogs(t *testing.T) {
	b, _, prov := testClassicBroker(t, 2)
	b.classicConverge(context.Background())
	s0 := slotByIndex(t, b, 0)
	prov.mu.Lock()
	prov.logs[s0.ContainerID] = logRunning
	prov.logs[slotByIndex(t, b, 1).ContainerID] = logIdle
	prov.mu.Unlock()

	b.detectClassicJobs(context.Background())

	s0 = slotByIndex(t, b, 0)
	if s0.State != slots.Running || s0.Job == nil {
		t.Fatalf("slot 0 = %+v, want running", s0)
	}
	if strings.ContainsRune(s0.Job.DisplayName, '\x1b') || !strings.HasPrefix(s0.Job.DisplayName, "build") {
		t.Fatalf("display name not sanitized/parsed: %q", s0.Job.DisplayName)
	}
	if s0.Job.Repo != "me/repo" {
		t.Fatalf("repo = %q", s0.Job.Repo)
	}
	if s1 := slotByIndex(t, b, 1); s1.State != slots.Ready {
		t.Fatalf("idle slot changed state: %+v", s1)
	}
}

func TestClassicExitCountsResultAndRecycles(t *testing.T) {
	cases := []struct {
		name          string
		logs          string
		code          int64
		ok, failed    int64
		wantFailEvent bool
	}{
		{"succeeded", logPassed, 0, 1, 0, false},
		{"failed", logFailed, 0, 0, 1, false},
		{"crashed mid-job", logRunning, 137, 0, 1, true},
		{"idle exit", logIdle, 0, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, api, prov := testClassicBroker(t, 1)
			b.classicConverge(context.Background())
			s := slotByIndex(t, b, 0)
			prov.mu.Lock()
			prov.logs[s.ContainerID] = tc.logs
			prov.mu.Unlock()
			b.detectClassicJobs(context.Background())

			prov.exitContainer(s.ContainerID, tc.code)
			waitFor(t, "slot freed", func() bool { return slotByIndex(t, b, 0).RunnerName != s.RunnerName })

			c := b.Status().Counters
			if c.Completed != tc.ok || c.Failed != tc.failed {
				t.Fatalf("counters ok=%d failed=%d, want %d/%d", c.Completed, c.Failed, tc.ok, tc.failed)
			}
			if api.idOf(s.RunnerName) != 0 {
				t.Fatal("exited runner left registered on GitHub")
			}
			// The slot cycles: the next converge registers a fresh runner.
			b.classicConverge(context.Background())
			if n := slotByIndex(t, b, 0); n.RunnerName == "" || n.RunnerName == s.RunnerName {
				t.Fatalf("slot did not re-register a fresh runner: %+v", n)
			}
		})
	}
}

func TestClassicExitWithDurationRecorded(t *testing.T) {
	b, _, prov := testClassicBroker(t, 1)
	b.classicConverge(context.Background())
	s := slotByIndex(t, b, 0)
	prov.mu.Lock()
	prov.logs[s.ContainerID] = logPassed
	prov.mu.Unlock()
	b.detectClassicJobs(context.Background())
	time.Sleep(5 * time.Millisecond)
	prov.exitContainer(s.ContainerID, 0)
	waitFor(t, "slot freed", func() bool { return slotByIndex(t, b, 0).RunnerName != s.RunnerName })
	if c := b.Status().Counters; c.DurationCount != 1 || c.DurationMsSum < 0 {
		t.Fatalf("duration counters = %+v", c)
	}
}

func TestClassicStartupCleanupOnlyOwnStaleRunners(t *testing.T) {
	b, api, _ := testClassicBroker(t, 1)
	stale := api.add("ben-s0-0123abcd", "offline", false)
	keep := map[string]int64{
		"online own":       api.add("ben-s1-aaaa0000", "online", false),
		"busy own":         api.add("ben-s2-bbbb0000", "offline", true),
		"other person":     api.add("andrew-s0-cccc0000", "offline", false),
		"prefix lookalike": api.add("bennett-s0-dddd0000", "offline", false),
		"prefix extension": api.add("ben-laptop-s0-eeee0000", "offline", false),
		"hand-made runner": api.add("ben-build-box", "offline", false),
		"scale-set runner": api.add("bookbuilder-s0-ffff0000", "offline", false),
	}
	// A runner tracked by a local slot (adopted container) is never stale.
	tracked := api.add("ben-s0-99990000", "offline", false)
	b.slots.Adopt(0, "ben-s0-99990000", "cid-adopted", false)

	if err := b.cleanupStaleRunners(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(api.deleted) != 1 || api.deleted[0] != stale {
		t.Fatalf("deleted %v, want only the stale own runner %d", api.deleted, stale)
	}
	for what, id := range keep {
		if api.idOf(nameOf(api, id)) == 0 {
			t.Errorf("%s runner was deleted", what)
		}
	}
	if api.idOf("ben-s0-99990000") != tracked {
		t.Error("tracked runner deleted")
	}
}

func nameOf(api *fakeClassic, id int64) string {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.runners[id].Name
}

func TestClassicStartupCleanupListFailure(t *testing.T) {
	b, api, _ := testClassicBroker(t, 1)
	api.listErr = errors.New("boom")
	if err := b.cleanupStaleRunners(context.Background()); err == nil {
		t.Fatal("list failure swallowed")
	}
}

func TestClassicZombieProbeUsesRESTLookup(t *testing.T) {
	b, api, prov := testClassicBroker(t, 1)
	b.classicConverge(context.Background())
	s := slotByIndex(t, b, 0)
	// Registration vanished on GitHub; container idle locally.
	api.mu.Lock()
	delete(api.runners, api.idOf2(s.RunnerName))
	api.mu.Unlock()
	misses := map[string]int{}
	for i := 0; i < b.tm.zombieMisses; i++ {
		b.sweepOnce(context.Background(), misses)
	}
	if len(prov.removedIDs()) == 0 || b.Status().Counters.ZombiesReclaimed != 1 {
		t.Fatalf("zombie not reclaimed: removed=%v", prov.removedIDs())
	}
}

// idOf2 is idOf without locking (caller holds mu).
func (f *fakeClassic) idOf2(name string) int64 {
	for _, r := range f.runners {
		if r.Name == name {
			return r.ID
		}
	}
	return 0
}

func TestClassicStopNowDeregisters(t *testing.T) {
	b, api, _ := testClassicBroker(t, 2)
	b.classicConverge(context.Background())
	if err := b.Stop(context.Background(), StopNow, false, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := api.names(); len(got) != 0 {
		t.Fatalf("runners left registered after stop: %v", got)
	}
}

func TestClassicStatusShowsModeAndLabels(t *testing.T) {
	b, _, _ := testClassicBroker(t, 1)
	b.classicConverge(context.Background())
	st := b.Status()
	if st.Broker.Mode != string(config.ModeClassic) || strings.Join(st.Broker.Labels, ",") != "bookbuilder,linux-big" || st.Broker.RunnerPrefix != "ben" {
		t.Fatalf("status = %+v", st.Broker)
	}
	if !classicName.MatchString(st.Slots[0].RunnerName) {
		t.Fatalf("slot runner name = %q", st.Slots[0].RunnerName)
	}
}

func TestScaleSetStatusMode(t *testing.T) {
	b, _, _ := testBroker(t, 1, 0)
	if st := b.Status(); st.Broker.Mode != string(config.ModeScaleSet) || len(st.Broker.Labels) != 0 {
		t.Fatalf("scale-set status = %+v", st.Broker)
	}
}

// The full classic Run loop: cleans stale runners, fills slots, reacts to a
// job exit by re-registering, and stops cleanly on cancel.
func TestClassicRunLoop(t *testing.T) {
	b, api, prov := testClassicBroker(t, 2)
	stale := api.add("ben-s5-00000000", "offline", false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()

	waitFor(t, "slots registered", func() bool { return b.slots.Live() == 2 })
	waitFor(t, "stale runner cleaned", func() bool { return nameOf(api, stale) == "" })
	if st := b.Status().Broker.State; st != Active {
		t.Fatalf("state = %s", st)
	}

	first := slotByIndex(t, b, 0)
	prov.mu.Lock()
	prov.logs[first.ContainerID] = logPassed
	prov.mu.Unlock()
	prov.exitContainer(first.ContainerID, 0)
	waitFor(t, "slot re-registered", func() bool {
		s := slotByIndex(t, b, 0)
		return s.RunnerName != "" && s.RunnerName != first.RunnerName && s.State == slots.Ready
	})
	if b.Status().Counters.Completed != 1 {
		t.Fatal("job not counted")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
