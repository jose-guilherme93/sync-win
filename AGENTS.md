# AGENTS.md

This file is the official guide for AI agents working on SyncWin.

## Objective

SyncWin is a self-hosted system for synchronizing small user preference files and game save data from Linux devices to a central Docker server. The web dashboard shows online devices, last sync timestamps, live hardware telemetry (CPU, memory, disk, network), installed packages, and synced preference/save files. The system is intentionally lightweight and does not treat the server as a full environment snapshot store.

## Architectural summary

The project is built around three main components:

1. Server
   - Dockerized
   - Go + REST API with persistent SQLite state under /data (WAL journal mode, schema applied idempotently by `store.initSchema`)
   - stores small preference files and sync metadata
   - serves the web dashboard from the same origin (no CORS)
   - proxies Docker management commands to agents via command queue
   - brokers opt-in interactive remote sessions: it issues a one-time session ticket and relays bytes between a browser terminal and the agent's outbound tunnel, never naming a host or port
   - gates the dashboard with a single access token from the environment (`SYNCWIN_ACCESS_TOKEN`, 32+ characters), exchanged for a session (HttpOnly cookie/CSRF for the dashboard, bearer compatibility for API clients)
   - dispatches notifications via pluggable providers (Telegram, webhook, inbox)
   - never executes arbitrary commands on clients

2. Agent
   - runs locally on each Linux machine
   - collects small explicit preference files and game saves
   - reports device heartbeat, hardware telemetry, and installed packages
   - monitors Docker containers via local socket
   - reports the network topology on the slow inventory cycle: routes, ARP/NDP neighbours, wireless quality, tunnels, and the Tailscale peer list from the daemon's local API socket
   - executes Docker management commands (start, stop, restart, kill, remove, exec, compose, prune)
   - opt-in interactive remote access (off by default): keeps an outbound tunnel and, per session, asks the root helper to inject an ephemeral key and run `ssh` against the device's own loopback. The helper hosts the terminal, so an agent update restarts the agent without dropping the session
   - enforces local policy: any command type can be disabled via `/etc/sync-win/policy.json`
   - survives server outages via exponential backoff with jitter
   - persists state across restarts (systemd `StateDirectory`, so
     `/var/lib/sync-win/agent-state.json` for the service, falling back to
     `$XDG_STATE_HOME/sync-win/` when run by hand)
   - keeps the device credential in that state as well as in the unit/token
     file. A unit or token file lost by a bad update or an installer rollback is
     recoverable: the root updater reads the state (or the running daemon's own
     argv) and provisions `/etc/sync-win/device-token` before it writes a unit
     that names it, so a reboot no longer leaves a device with no agent

3. Web dashboard
   - Svelte 5 + TypeScript 6 + Vite 8 + Chart.js 4
   - token-first: a single access-token screen, configured only through the server's `.env`
   - Home is the fleet: a dense list with online state, last-seen time and inline CPU/RAM/disk percentage meters. The sidebar carries fleet and administration navigation only — never a device menu, not even a disabled one
   - device Overview: axis-labelled Performance/Network/Disk I/O charts whose legends show last/average/min/max for every series, plus load and cores, storage, interfaces, top processes and system facts
   - opening a device leaves the fleet: the sidebar is hidden, the device header shows identity plus a `Home` back button, and the 15 sections become one horizontally scrollable tab row (hardware · system · access) rendered by `shell/DeviceTabs.svelte`: Overview, CPU & Thermal, Memory, Storage, Network, Topology (the interactive network map), Sensors, Docker, Processes, Services (services and ports side by side with a detail drawer), Packages, Logs, Security (audit history plus host posture), Remote access, Settings
   - Docker container management (list, start/stop/restart/kill/remove, exec, compose, prune)
   - Remote access screen: tabbed SSH terminal (xterm.js, up to six concurrent sessions, tabs named by the running program) and a scrollable recent-session audit; device actions live in Settings → Maintenance
   - Lynis security audit: run audit, read the stored report (hardening index, warnings/suggestions/categories) and history; host posture (public listeners, pending updates, failed units)
   - fleet-wide Administration → Settings screen: the application log viewer (filter by level, category, device, time window; live tail; metadata detail) plus the log level and retention controls
   - fleet-wide Agents screen (sidebar, next to Findings): what each agent costs on its own machine — RSS and CPU as a share of that machine's capacity, a two-hour RSS line per device, the installed version against the one the server ships, and the last update outcome with its reason; the server version and signature availability head the screen
   - fleet-wide What's new screen (sidebar, next to Reports): the running server version and the newest two releases, read from the `CHANGELOG.md` shipped in the image via `GET /api/release-notes`; release-please owns the text, and an unavailable file says so instead of showing empty history
   - notification settings and inbox with real-time SSE push
   - device notes and attachments

## Repository structure

```text
sync-win/
├── server/
│   ├── cmd/server/main.go          # Entry point
│   ├── cmd/agentsign/main.go       # Ed25519 keygen/signing for agent updates
│   ├── internal/
│   │   ├── app/app.go              # All HTTP handlers and routes (~2,750 lines)
│   │   ├── store/                  # SQLite CRUD, aggregation, schema (initSchema)
│   │   ├── logging/                # Structured JSON logger, redaction, dedup
│   │   ├── notify/                 # Notification providers (Telegram, webhook, inbox)
│   │   ├── crypto/                 # AES-GCM encryption for provider configs
│   │   └── docker/                 # Docker command queue and broadcaster
│   ├── sync-win-agent.service           # Systemd unit template
│   ├── sync-win-agent-update.service    # Auto-update service
│   ├── sync-win-agent-update.timer      # Auto-update timer
│   └── sync-win-agent-update.path       # On-demand update trigger (daemon request)
├── agent/
│   ├── cmd/agent/main.go           # Entry point (CLI daemon mode)
│   ├── collectors/                 # 13 hardware/Docker collectors
│   │   ├── battery.go, cpu_cores.go, disk_partitions.go
│   │   ├── docker.go               # Docker socket reader (21 operations)
│   │   ├── hardware_id.go          # Hardware fingerprint metadata (never an authenticator)
│   │   ├── memory_expanded.go, network.go, thermal.go
│   │   ├── top_processes.go, logs.go, agent_impact.go
│   │   └── collectors.go           # Base interface and types
│   └── internal/
│       ├── bootstrap/bootstrap.go  # Agent initialization
│       └── contract/               # Machine-readable contract (contract.json + Go loader)
│           ├── contract.json       # Single source of truth for all limits and allowed paths
│           └── contract.go         # Embedded loader with runtime validation
├── web/
│   ├── src/
│   │   ├── App.svelte              # Shell wiring, auth, polling, topbar popovers
│   │   ├── components/
│   │   │   ├── shell/              # Sidebar, Topbar, DeviceList (app chrome)
│   │   │   ├── ui/                 # Icon, StatusDot, GaugeCard, StatCard, Skeleton, ConfirmDialog…
│   │   │   ├── screens/            # Home, DeviceOverview, CpuThermal, Memory, Sensors, Alerts, Reports, Storage, Network, Services, Security, Docker, Processes, Packages, RemoteAccess, DeviceSettings, DeviceLogs, AppSettings, ReleaseNotes
│   │   │   ├── DeviceModal.svelte  # Device detail tabs; variant="page" renders inline
│   │   │   ├── DockerTab.svelte    # Docker container list, actions, live state
│   │   │   ├── docker/             # Container side panel, compose editor, cleanup cards
│   │   │   ├── SystemMetrics.svelte    # Detailed hardware telemetry
│   │   │   ├── NotificationsModal.svelte  # Notification settings and inbox
│   │   │   └── NotificationToast.svelte   # Toast notifications
│   │   └── lib/
│   │       ├── theme.css           # Design tokens (single accent, status, series colours)
│   │       ├── router.ts           # Navigation store + NAV_GROUPS
│   │       ├── types.ts            # Shared Device / HardwareStats shapes
│   │       ├── insights.ts         # Alert thresholds (single source)
│   │       ├── device-logs.ts      # Device log viewer types, formatting, query building
│   │       ├── docker.ts           # Docker wire-shape normalisation, filters, parse helpers
│   │       ├── docker-client.ts    # Docker command queue, result polling and live stream
│   │       ├── flags.ts            # VITE_MOCK_* switches for screens without an API
│   │       ├── format.ts           # Timestamp/byte/severity helpers (guards the Go zero time)
│   │       ├── telemetry-store.ts  # Telemetry state management
│   │       └── telemetry-cache.ts  # 60s TTL cache
│   └── dist/                       # Production build (served by Go server)
├── docker/
│   ├── Dockerfile.server           # Multi-stage: Go + Node -> Alpine
│   ├── Dockerfile.server.dev       # Dev server with air hot-reload
│   ├── Dockerfile.web.dev          # Vite dev server (HMR)
│   └── Dockerfile.test-device      # Ubuntu + systemd test device for the dev stack
├── scripts/
│   ├── install.sh                  # Agent installer (616 lines, idempotent)
│   └── dev-test-agents.sh          # Alpine pair + one systemd Ubuntu test device
├── docs/
│   └── INSTALL.md                  # Installation architecture and security
├── data/                           # Runtime: SQLite DB + mirrored preference files
├── data-dev/                       # Runtime for the dev stack (gitignored)
├── Makefile                        # make dev / make prod / make test / make help
├── compose.yaml                    # Paste-and-run single-server stack (pulls the image)
├── compose.dev.yaml                # Dev stack: server (hot-reload) + web (HMR)
├── compose.prod.yaml               # Production stack (built image, named volume)
├── LICENSE                         # MIT
├── AGENTS.md
├── ARCHITECTURE.md
├── COLLECTION-CONTRACT.md
├── DATA-MODEL.md
├── SNAPSHOT-FORMAT.md
├── README.md
├── ROADMAP.md
└── SECURITY.md
```

## Branches

`develop` is the default branch and the only place work lands. `main` is the
release branch: it receives a merge from `develop` when a release is due and
nothing else. Do not commit to `main` directly, and do not open a feature PR
against it.

1. Branch from `develop` (`git worktree add ../sync-win-<topic> -b <branch> develop`).
2. Open the pull request against `develop`.
3. When a release is due, merge `develop` into `main`. That push is what
   release-please sees, and it answers with the release pull request.

Every other branch in the repository is stale; two branches is the whole model.

`make release` runs the path end to end (merge `develop` into `main`, wait for
release-please, merge its pull request, wait for the image): one command, no
hand-stepped waits, and every gate intact. The release pull request runs its CI
jobs with every expensive step skipped, because it only rewrites the version
files; the full suite runs again on the merge to `main`, and `Release` publishes
only after that run is green.

## Commit and release convention

Commits follow [Conventional Commits](https://www.conventionalcommits.org/).

**release-please decides the version.** `.github/workflows/release-please.yml`
reads the commits on `main` and keeps one open pull request containing the next
version in `version.txt` and `.release-please-manifest.json`, plus a
`CHANGELOG.md` section written from the commit subjects (`feat` = minor,
`fix`/anything else = patch, `feat!`/`BREAKING CHANGE` = major).

Merging that pull request is what decides a release. `.github/workflows/release.yml`
then runs on the CI completion for that merge, publishes the image **before** it
creates the tag, and opens the GitHub release with the section release-please
wrote. It only acts when the manifest is ahead of the newest tag, so an ordinary
merge is a no-op.

- Never bump `version.txt`, the manifest or a tag by hand.
- Never write the changelog section for a release by hand: release-please owns
  that file, and a hand-written heading is a merge conflict waiting to happen.
- `main` is protected: every change arrives through a pull request with all CI
  checks required, administrators included.
- Release Please opens its PR with `RELEASE_PLEASE_TOKEN` when that secret is
  set. With the default token GitHub does not run workflows on the PR, so CI
  would never report and a protected `main` could not merge it.

## Distribution

The server image is published to Docker Hub (`docker.io/joseguilherme93/sync-win`)
and mirrored to GHCR, tagged `<version>`, `v<version>` and `latest` on every
release. Publishing happens **before** the tag is created, so a tag always has a
matching image. Never reorder those steps.

**The agent ships inside the server image.** `docker/Dockerfile.server` compiles
`agent/cmd/agent` in a build stage and copies the binary to `/app/sync-win-agent`,
which the server serves at `GET /api/agent/download`. Its version is extracted
from `agent/internal/contract/contract.json` into `/app/agent-version.txt` at
build time and reported by `GET /api/agent/version`.

Two consequences worth remembering:

- There is no separate agent release. Publishing the server image *is* the agent
  release, so an agent fix is a server image. Do not add a second artefact.
- The advertised version and the served binary must always come from the same
  build. Deriving the version from an env var instead once left a dev server
  advertising an older version than the binary it handed out, and the updater
  rejects that mismatch, so no agent could update at all.

A device does not pull the image: it downloads the binary over HTTP and swaps the
file. The image being current is necessary but not sufficient — the device still
needs a trigger, which is the update timer plus the path unit.

The release build **must sign the agent**, and the signature must be inside the
image. BuildKit does not include a BuildKit secret's content in the cache key
for a `RUN --mount=type=secret`, so an unsigned agent layer can survive every
release after the key is added. The build therefore takes `AGENT_BUILD_NONCE`
(the commit SHA in the release workflow) to invalidate that layer, and
`REQUIRE_AGENT_SIGNATURE=1` to fail when the key is missing or no signature was
produced. An image with an empty `/app/sync-win-agent.sig` is a broken release:
the updater fails closed and no device can update. Every published image must
have a non-empty signature file and an embedded public key.

## How to develop

- Keep changes small and explicit.
- Prefer minimal features over speculative architecture.
- Update documentation whenever the product direction changes.
- Keep the server safe and lightweight.
- Keep the agent focused on explicit file collection and sync operations.
- The contract (`COLLECTION-CONTRACT.md` + `agent/internal/contract/contract.json`) is the single source of truth for what the agent collects and sends.
- Use the Makefile for environment work: `make dev` (containers, server hot-reload + web HMR, data in `data-dev/`), `make prod` (containers, built image, data in `data/`), `make help` for the rest.
- The dev stack signs itself in: `compose.dev.yaml` sets `SYNCWIN_ACCESS_TOKEN` (a fixed `dev-access-token-0123456789abcdef`) and passes the same value to the dashboard as `VITE_ACCESS_TOKEN`, which exchanges it for a normal session cookie. `make dev-token` prints the token and checks that sign-in answers `200`.
- `make dev-agents` starts two 64 MB Alpine containers running the real agent against the dev stack, so the dashboard has devices reporting telemetry without a VM per device. `make dev-agents-full` adds one privileged Ubuntu systemd container with journald, apt, nginx, Lynis, the host Docker socket, sshd and a `devuser` account with the remote-access helper, which is what exercises Services, Logs, Packages, Security, Docker and real Remote access sessions. `make dev-agents-down` removes them; the device records stay.
- `compose.yaml` is the stack a new user copies from the README: it pulls the published image and needs only `SYNCWIN_SECRET_KEY` and `SYNCWIN_ACCESS_TOKEN`. Keep it dependency-free — no checkout, no build, no other required variable.
- `compose.prod.yaml` is for deploying from a checkout; `compose.dev.yaml` is for working on the code.

## Device tabs: the information standard

Every device tab must let a senior DevOps engineer diagnose its subject without
leaving the tab, and must make the limits of the data explicit. A single
aggregate, or a top-ten list presented as the machine, is not enough: it creates
an impression instead of an answer.

Each tab answers, at minimum:

- **What is this?** The current shape of the subject: counts, states and a
  breakdown, not one number.
- **Is it healthy?** Severity against the shared thresholds, and how fresh the
  sample is.
- **What does it cost?** CPU, memory, I/O, errors, blocked work, growth.
- **What needs attention?** Stopped, zombie, failed, full, stale, degraded — and
  a way to inspect exactly those rows.
- **What is the scope of the data?** Whole machine versus a reported sample, and
  why. Never present a sample as the whole.
- **Absent, not reported, and zero are different.** Say which one the user is
  looking at.

Rules for adding detail:

- Show granular rows with identity (PID, name, user, command), state and the
  numbers needed to decide. Prefer a breakdown over an aggregate.
- Pair every top-N list with a full tally and a label such as
  "N reported of M total".
- State units and semantics next to the number: CPU share of all cores versus
  one core, RSS versus virtual memory, age versus start time.
- Keep the **collector** cost flat: one small file per object where possible,
  capped lists, enrich only reported rows, no second full scan just to fill a
  column, and no new work per cycle for a screen nobody has open.
- Keep the **browser** cost flat: one snapshot per poll, filters and sorts in
  memory over capped lists, no per-row timers or subscriptions, no hidden
  charts.
- Every cap belongs in `agent/internal/contract/contract.json` and in
  `COLLECTION-CONTRACT.md`.

The Processes tab is the reference implementation: one `/proc/<pid>/stat` read
per process, a full state tally (`total`, `running`, `sleeping`, `disk_sleep`,
`stopped`, `zombie`, `other`, `threads`), reported top consumers plus every
stopped/zombie row, and user, command, threads and age only for the rows that
will be shown.

## Parallel agents

Two agents must never share a working directory. The git index is shared, so
`git add -A` stages another agent's uncommitted work. This has happened: a
`docs(memory)` commit absorbed eight files of in-flight work, was pushed, and
left `develop` failing lint on a mid-edit snapshot.

- **Always** create a worktree for a task, even when the main checkout looks
  clean, and base it on `develop`. A clean `git status` is not evidence the tree is yours: another agent
  may be between edits, or have staged work you cannot see.
  `git worktree add ../sync-win-<topic> -b <branch> <base>`.
- Never `git add -A` or `git commit -a`, in a worktree or anywhere else. Stage
  explicit paths.
- Run `git status --short` before staging and read every entry. A path that is
  not yours means stop.
- Remove the worktree once the task lands: `git worktree remove <path>`. A
  container that mounted the tree holds root-owned files inside it, so
  `rm -rf` may need `sudo` after the stack is down.
- Compose file binds use absolute paths. A second stack serving a worktree must
  mount that worktree, or it silently serves the main checkout instead.

See `.agent-memory/decisions/parallel-agents.md` for the full incident and the
worktree mechanics.

## Verification discipline

A change is not verified until the exact thing that will run in production has
run. Two failures in this repository's history were both "verified" work that
had never been executed in its real form.

- **Never verify a pipeline by seeding its output.** A device Logs screen was
  signed off against rows inserted straight into the database, which bypassed
  the agent entirely. The screen looked correct while the real path had never
  worked once, and the released "fix" left production unchanged. Exercise the
  producer, not the table.
- **Do not commit a tree that does not compile.** Run the build and the tests
  before ending a work session, not after. A half-applied edit left for the next
  session is indistinguishable from a finished one.
- **Distinguish absent from broken.** An unreadable resource and an empty one
  look identical unless the code says which. Return an error with the underlying
  cause (stderr, status, reason) rather than a bare nil.
- **Do not swallow errors that matter.** Tolerating an older peer is not the
  same as ignoring a failure; if a step is skipped, say so where a human will
  see it.
- **Understand where a value comes from before changing how you react to its
  absence.** An installer skipped the unit templates with a quiet warning. That
  silence was treated as the bug, so the warning became a hard failure. The real
  bug was that it looked for them at `/app`, a path that only exists inside the
  server container, so it had never found them on any device. The hard failure
  then tripped the rollback trap and refused to install the agent at all. The
  quiet warning was a symptom; the wrong path was the disease.
- **Never let a non-essential step abort the whole operation.** The installer
  rolls back on any non-zero exit. Automatic updates being unavailable is a
  degraded outcome; refusing to install the agent is a broken one. Keep those
  separate, and only make the essential steps fatal.
- **Never run a restarting operation from the terminal it restarts.** A remote
  terminal is a child of the agent. Anything that stops or restarts the agent —
  the installer, `sync-win-agent update`, `restart_agent` — must first move
  itself behind PID 1 (`systemd-run --collect`) when `SYNCWIN_REMOTE_SESSION` is
  set, and a rollback must always leave a startable unit. A device whose only
  way in is that terminal has no recovery path at all.
- **A failing test is a finding until proven otherwise.** Four tests failing at
  once once exposed a filter that folded an unset value onto a default. Check the
  code before changing the test.
- Run `golangci-lint` the way CI does, with `--new-from-rev`. In a worktree,
  `.git` is a file pointing outside the mount, so the diff filter silently does
  nothing; mount the parent `.git` and set `GIT_DIR`/`GIT_WORK_TREE` or the run
  will report every pre-existing issue and look like a regression.

## Commit types drive the release version

The release workflow derives the version from commit subjects. A fix typed as
`feat` publishes a minor release for what is only a correction, which is a
promise about new surface area that was not made.

- Use `fix:` for corrections, including a change that only exists to make
  another fix reach a device.
- Use `feat:` only for genuinely new user-visible capability.
- Never edit versions or tags by hand.

## How to run tests

From the repository root:

```bash
make test           # server + agent go test, web unit tests + svelte-check
make test-race      # server + agent go test with the race detector
make test-installer # the installer's remote-session guard cases
make e2e-remote     # a remote session must survive an agent restart (dev stack)
make lint           # go vet + svelte-check
```

Or the underlying commands directly:

```bash
cd server && go test ./...
cd ../agent && go test ./...
cd ../web && npm install && npm run test && npm run check && npm run build
```

The dashboard test runner is Vitest (jsdom + @testing-library/svelte); test
files live next to the code as `*.test.ts`. `npm run test:watch` runs in watch
mode. CI runs `go test -race` and `npm run test` for every push.

Use the most direct command for the module being changed.

## How to add collectors

- Place new collectors under `agent/collectors`.
- Each collector must target a small, explicit file set.
- Do not scan broad parts of the home directory.
- Favor allowlists and file-type filters.
- Exclude tokens, secrets, flat secret stores, and credentials by default.
- Add tests that validate filtered paths and allowed file types.

## How to add Docker collectors

- Docker collectors live in `agent/collectors/docker.go`.
- They communicate with the Docker Engine via the UNIX socket (`/var/run/docker.sock`) using HTTP over `net.Dial("unix", ...)`.
- All container IDs must be validated against injection (`validContainerID()`).
- Docker exec commands must have a 30s timeout and 64KB output cap.
- Compose file writes must be restricted to valid compose filenames.
- All Docker operations should check `DockerIsAvailable()` before execution.
- Docker data queries return structured JSON in the command message field.

## How to add preference sync logic

- Place sync logic in the agent or the server API layer.
- Keep the payload small and text-based.
- Store user data only when it is explicitly allowed.
- Keep sync status and last sync timestamps in the model.
- Add tests around online/offline state and file filtering.

## How to add notification providers

- Place new providers under `server/internal/notify`.
- Each provider implements the `Provider` interface: `Name()`, `Label()`, `Description()`, `PublicFields()`, `Validate()`, `Send()`, `Test()`.
- Register via `init()` to auto-register on import.
- Add provider tests in `notify_test.go` using the `testProvider` helper.
- Provider credentials must be encrypted with `crypto.EncryptConfig` before storage.
- Secrets are never returned to the frontend; `PublicFields()` declares which fields are safe to expose.
- Keep the dispatch fan-out non-blocking: provider failures never block other providers or the inbox.
- Event labels and descriptions live in `notify.EventCatalog` and are served by `GET /api/notifications/events`; do not keep a second list in the dashboard. In-app event selection, sound and volume are stored on the `web_inbox` config row; `events_set` distinguishes a deliberate empty selection from a legacy row.

## Security rules

- The dashboard has no accounts and no registration: `SYNCWIN_ACCESS_TOKEN` (32+ characters) is the only credential, read from the environment and never stored. A missing or short token leaves sign-in disabled with a `503` naming the variable, while agents keep syncing with their own device tokens.
- Never execute arbitrary shell commands remotely. The single exception is the
  opt-in remote-access tunnel: dual-gated by `SYNCWIN_ENABLE_REMOTE_ACCESS` and
  the device's `allow_remote_access`, with the agent dialing its own loopback.
- Never store secrets in plaintext.
- Never copy the entire home directory.
- Never include passwords, KWallet, tokens, keys, or browser credentials.
- Never accept oversized or binary data by default.
- Never perform destructive actions without confirmation and a clear safety check.

## Performance rules

- Prefer allowlists that read only small selected files.
- Avoid full filesystem scans.
- Keep idle memory usage low.
- Use small payloads and short sync intervals.
- Store only what is needed for the dashboard and user preference view.

## Compatibility rules

- Linux is the target platform.
- KDE is the first supported desktop, but the design should remain extensible.
- The initial system should support typical Linux desktop environments without requiring broad full-machine processing.

## Architecture rules

- Do not alter the architecture without updating documentation.
- Do not add snapshot or restore features unless the product definition changes again.
- Keep server and agent responsibilities clearly separated.
- Prefer small text files and explicit metadata over large dynamic models.

## Testing rules

- Add tests for new file collectors and sync logic.
- Validate device online state, last sync timestamps, and filtering behavior.
- Keep tests focused on real behavior rather than mock-only assertions.

## Dependency rules

- Do not add dependencies without a strong reason.
- Prefer the standard library and minimal runtime features.
- Keep the project small and deliberate.

## Data handling rules

- Do not store secrets.
- Ignore sensitive paths by default.
- Do not collect the entire `~/.config` tree automatically.
- Prefer explicit allowlists and selected application paths.
- Only store small text files as the main persistent payload.

## AI workflow rule

When working in this repository, do not bypass required documentation and contract updates. If a change affects the architecture or product direction, it must be reflected in the project docs and roadmap.

## Project memory

Durable project decisions and session handoffs live in `.agent-memory/`. Read the relevant memory entries before resuming multi-step work; update the active context and session log when the work changes.
