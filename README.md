# deckhand

Self-hosted GitHub Actions runners on your own machine — **one registration in
GitHub, load-balanced across local container slots, with a live TUI dashboard.**

```
$ deckhand dash

deckhand  active
scale set "deckhand" on https://github.com/me/repo — session 42m

  SLOT  STATE     ELAPSED  JOB
  0     busy      3m12s    test-shard-1  me/repo
  1     busy      1m40s    lint          me/repo
  2     ready     12s      waiting for a job
  3     idle      55m

  2/4 busy   jobs 148 ok / 3 failed   zombies reclaimed 1

 12:04:11 slot 0  job started: test-shard-1 (me/repo)
 12:05:02 slot 1  job started: lint (me/repo)

[+/-] slots  [p] pause/resume  [d] drain  [s] stop daemon  [q] quit
```

## Why

Hosted runner minutes are expensive; a laptop or spare box is usually idle.
Classic self-hosted setups make you register and babysit N runner entities.
deckhand uses GitHub's [Runner Scale Set APIs](https://github.com/actions/scaleset)
(the protocol behind Actions Runner Controller) instead:

- **One scale set entity** registered with GitHub — GitHub queues jobs against
  it, deckhand accepts as many as it has capacity for.
- **Slots, tunable at runtime** — `deckhand scale 6` (or `+`/`-` in the TUI).
  A slot is capacity for one concurrent job; each accepted job runs in a fresh
  ephemeral container ([`actions-runner`](https://github.com/actions/runner)
  image) that is destroyed afterwards. No state leaks between jobs.
- **A real dashboard** — slots, jobs, elapsed time, an event feed, and
  controls, over a local unix socket.

## Quick start

```sh
brew install go && go install github.com/roark-dev/deckhand/cmd/deckhand@latest  # or grab a release binary

cd ~/my-repo               # deckhand init reads the git remote to pre-fill the target
deckhand init              # auth: reuse your `gh` login (nothing to create or paste),
                           # or browser device-code sign-in, or a token you provide
deckhand service install   # generates + starts the launchd/systemd service (or run `deckhand up`)
deckhand dash              # dashboard
```

With `gh` auth, deckhand stores **no credential at all** — it asks the gh CLI
at startup. `deckhand doctor` verifies the whole setup end to end.

### Multiple repos on one machine

Just `cd` into another repo and `deckhand init` again — each repo gets its own
instance (config, daemon, socket, and service) under
`~/.deckhand/instances/<org>-<repo>/`, keyed by the git remote. Every command
auto-targets the instance for the repo you're in; from elsewhere, pass
`--instance <name>` (or `DECKHAND_INSTANCE`). `deckhand instances` lists them.

```sh
cd ~/repo-a && deckhand init && deckhand service install
cd ~/repo-b && deckhand init && deckhand service install   # a second, independent instance
deckhand instances                                          # see both
deckhand dash --instance <name>                             # target one from anywhere
```

Then point workflows at it:

```yaml
jobs:
  test:
    runs-on: deckhand   # the scale set name from `deckhand init`
```

**Token**: a fine-grained PAT with **Administration: read/write** on the target
repo (repo-level), or **Self-hosted runners: read/write** on the org
(org-level). GitHub Apps are also supported (`github.auth.app` in the config)
and recommended for long-lived installs — see `examples/config.yaml`.

**Requirements**: a Docker daemon (Colima, OrbStack, Docker Desktop, or native
Linux) and Go 1.26+ if building from source. Runners are linux containers on
whatever architecture your docker host runs.

## Configuration

`~/.deckhand/config.yaml` (see [`examples/config.yaml`](examples/config.yaml)
for every field):

```yaml
github:
  url: https://github.com/me/repo        # or an org URL
  auth:
    token_env: DECKHAND_GITHUB_TOKEN     # or token_file / token / app
scale_set:
  name: deckhand                          # what `runs-on:` references
slots:
  count: 4        # max concurrent jobs; also tunable at runtime
  warm: 0         # keep N runners pre-registered for instant job pickup
  cpus_per_slot: 2 # optional cpuset pinning (0 = off)
runner:
  image: ghcr.io/actions/actions-runner:latest  # pin a digest! (daemon + doctor warn on tags)
  memory_mb: 4096   # per-job memory cap (0 = unlimited)
  pids_limit: 2048  # per-job process cap (fork-bomb protection)
metrics:
  listen: 127.0.0.1:9642   # optional Prometheus endpoint
```

## Sharing one label across machines (classic mode)

A runner scale set is a single routing target: GitHub commits a queued job
to one scale set when it queues it. If two people each run deckhand with a
scale set labeled `bookbuilder` and the chosen one's machine is asleep, the
job waits for that machine — the other one never sees it.

**Classic mode** registers each slot as an ephemeral, single-job classic
self-hosted runner instead. GitHub hands a queued job to *any* online, idle
runner whose labels match and skips offline ones, so several machines can
serve one label with natural failover. Everything else — slots, ephemeral
containers, the pinned image, CPU pinning, caches, `status`/`dash` — is the
same.

| Use | When |
|---|---|
| `mode: scaleset` (default) | One machine serves a label. Fewest GitHub registrations; job lifecycle comes straight from GitHub's message stream. |
| `mode: classic` | Several machines (people) serve the **same** label and a job should go to whoever is online. |

Two people sharing `bookbuilder` each add this to their own instance config
(only `name_prefix` differs — it **must** be unique per machine):

```yaml
mode: classic
classic:
  labels: [bookbuilder]   # what `runs-on:` references
  name_prefix: ben        # Andrew uses `andrew`; runners are named ben-s0-1a2b3c4d …
github:
  url: https://github.com/my-org/my-repo
  auth: {gh: true}
# no scale_set: block in classic mode (and no slots.warm — every idle
# classic runner is already warm)
```

Workflows use the label alone: `runs-on: bookbuilder`. Just-in-time classic
runners carry exactly the configured labels — no implicit `self-hosted` /
`Linux` / `X64` — so `runs-on: [self-hosted, bookbuilder]` would not match.

Switching an existing label from scale sets to classic: **delete the old
scale set(s) carrying that label first** (on every machine). A scale set
still registered with the label can keep claiming jobs even while its
listener is offline — the very failure classic mode avoids.

How classic mode behaves:

- Each slot mints a JIT runner config (`POST …/actions/runners/generate-jitconfig`,
  Default runner group) and starts one container; the runner takes one job,
  exits, the slot is reaped and a fresh runner registered.
- Job start/finish come from the runner's own log (`Running job: …`,
  `… completed with result: …`), since there is no message stream.
- `pause`, `drain` and `stop` deregister idle runners (registration first —
  GitHub refuses to delete a runner that was just handed a job, so a job is
  never killed by a cull), letting GitHub route queued jobs to the other
  machines.
- On startup deckhand deletes **only** its own stale registrations: offline,
  not busy, not tracked locally, and named exactly `<name_prefix>-s<N>-<8 hex>`.
  Other people's runners (and longer prefixes like `bennett`) never match.
- `deckhand doctor` mints (and discards) a registration token to prove the
  credential can register runners, and lists this machine's runners.
- Same token permissions as scale sets: repo **Administration: read/write**
  (or org **Self-hosted runners: read/write**); gh CLI, PAT and GitHub App
  auth all work.

## Watchdog

deckhand cross-checks GitHub's view against its own every 30s:

- **Scale-set mode:** if the scale set's statistics show more assigned jobs
  than deckhand has live runners — with free slots to run them — for longer
  than `watchdog.after` (default 2m), the message session is re-created (a
  wedged long-poll, e.g. on a flaky or HTTPS-intercepting network, otherwise
  strands those jobs until a restart). Running jobs are untouched.
- **Classic mode:** a registered runner still offline on GitHub after
  `watchdog.after` is reported once — that machine can't reach GitHub; jobs
  go to the other machines meanwhile.

`status` and `dash` show the last action (e.g. `watchdog: session refreshed:
assigned jobs not received …`); `deckhand_session_refreshes_total` counts
refreshes. Tune or disable with `watchdog: {after: 5m}` / `{disabled: true}`.

## How it works

```
GitHub (one runner scale set)
   │  long-poll message session: job available / started / completed
   ▼
deckhand daemon ── control API (unix socket) ── TUI / CLI
   │  per accepted job: mint a single-job JIT config,
   ▼  run one ephemeral runner container, destroy it after
docker (Colima / OrbStack / Docker Desktop / Linux)
```

- The daemon holds the **only** credential (PAT or App key). A job container
  receives exactly one secret: its single-job JIT runner config, via env.
- **What persists across jobs** (everything else dies with the job's
  container): the per-slot toolchain cache (`RUNNER_TOOL_CACHE` →
  `/opt/hostedtoolcache`, so `actions/setup-*` hits "Found in cache" from job
  #2 instead of re-downloading forever) and any `runner.cache_paths` you
  configure (e.g. `/home/runner/.npm`). `deckhand caches list|wipe` shows and
  resets them. Per-job fixed overhead is what host contention amplifies —
  keeping these caches warm is the single biggest latency lever on a shared
  box. Corollary for workflows: on self-hosted, **drop `cache:` on
  `actions/setup-node` and similar** — restoring a remote cache tarball
  duplicates what already persists locally and just adds network + extract
  cost.
- **Contention is the latency driver on a shared box.** Size
  `slots × cpus_per_slot` to the host CPUs (`deckhand doctor` warns on
  oversubscription), and watch `deckhand_job_duration_seconds_min/max` —
  widening variance across identical jobs is the oversubscription tell.
  Queue latency (`deckhand_job_queue_seconds_*`) shows when demand outruns
  slots.
- Containers are labeled; if the daemon restarts it **adopts** the running
  fleet from `docker ps` — a mid-job runner is never orphaned or killed.
- Laptop-aware: sleep/wake is detected and the GitHub session resyncs;
  docker-down means deckhand stops accepting jobs (they queue on GitHub)
  rather than accepting work it can't run.
- A runner whose registration GitHub reaped (network blip mid-handshake) is
  detected — jobless container + gone from GitHub, debounced — and reclaimed
  automatically.

## Security model

Self-hosted runners execute whatever code lands in your workflows. Baseline
rules, enforced or defaulted by deckhand:

- Job containers get **no host mounts** and no credentials beyond their
  single-job JIT config. They run with `no-new-privileges`, a pids limit
  (default 2048) and an optional memory cap (`runner.memory_mb`).
- Persistent caches are state one job can poison for later jobs on that
  slot. Acceptable only under this tool's baseline trust model (private
  repos, trusted collaborators, no fork PRs); `runner.tool_cache: false` and
  an empty `cache_paths` disable persistence entirely, and
  `deckhand caches wipe` resets it after any suspected poisoning.
  `runner.expose_docker_socket` exists for docker-in-workflow needs but hands
  job code root-equivalent control of the docker host — leave it off unless
  you need it and trust every workflow.
- Workflow-controlled text (job names, logs) is stripped of terminal escape
  sequences before it reaches your terminal, the event stream, or the log.
- The control socket is owner-only from creation and every connection's peer
  uid is verified (`SO_PEERCRED`/`LOCAL_PEERCRED`).
- Pin `runner.image` by digest (`image@sha256:...`) — a mutable tag is a
  supply-chain risk; the daemon and `deckhand doctor` warn if you don't.
- **Never** attach deckhand to a public repo that accepts fork PRs; fork code
  would execute on your machine.
- On macOS + Colima, keep the VM's mounts restricted (`templates/colima.yaml`)
  so container escapes via an exposed docker socket can't reach `~/.aws`,
  `~/.ssh`, etc. `deckhand doctor` checks this posture.
- Put the GitHub credential in `token_file` (0600) rather than env vars when
  running under launchd/systemd — see the comments in `templates/`.

## Operations

| Task | Command |
|---|---|
| Dashboard | `deckhand dash` |
| One-shot status | `deckhand status` |
| Change capacity | `deckhand scale 6` |
| Stop taking jobs (queue on GitHub) | `deckhand pause` / `resume` |
| Finish jobs, take nothing new | `deckhand drain` |
| Stop daemon (drains first) | `deckhand stop` (`--now --force` to kill) |
| A slot's container logs | `deckhand logs 2 --tail 200` |
| Free a wedged slot | `deckhand reclaim 2` |
| Health checks | `deckhand doctor` |
| Share a label across machines | `mode: classic` (see above) |

Run at login: `templates/com.deckhand.daemon.plist` (macOS launchd) or
`templates/deckhand.service` (systemd).

## Status

Early. The scale-set API is GitHub **public preview**; deckhand pins
`actions/scaleset` and may need updates as that API evolves. Issues and PRs
welcome.

## License

MIT
