---
id: sessions/261206-bughunt
type: session
title: "Bug hunt: installer, collectors, store, tunnel and dashboard"
description: >-
  A deliberate hunt across five areas found and fixed latent bugs that the
  suite did not cover: credentials in a world-readable unit, save sync aborted
  by one unreadable directory, guest time double-counted, reserved blocks shown
  as used, dead duplicate detection, history windows truncated to their oldest
  rows, data surviving device deletion, a root helper panic on resize, a dead
  terminal that never closed, and several dashboard arithmetic faults. Every
  fix has a test that fails on the old code.
tags: [bugfix, installer, agent, store, remote-access, dashboard, tests]
source: agent
created: 2026-12-06
updated: 2026-12-06
status: active
---

## How it was found

Five read-only audits in parallel (server HTTP/auth, store SQL, tunnel/remote,
agent collectors, dashboard lib) plus a manual pass over `scripts/install.sh`.
Every reported finding was verified against the code before a fix; some
auditor claims were adjusted (the disk accounting relation is `used + free =
total`, not `used + free + reserved = total`).

## Fixed, with the rule each one restores

- **Installer** — a detached install (inside a remote terminal) dropped
  `SYNCWIN_LYNIS`, `SYNCWIN_USER`, `SYNCWIN_GROUP` and `AUTO_INSTALL_DEPS`
  because `SYNCWIN_DETACH_PASSTHROUGH` named `SYNCWIN_INSTALL_LYNIS`, a
  variable nothing reads. A reinstall with auto-update disabled left the old
  timer and path unit enabled, and readiness then reported false problems.
- **Collectors** — `/proc/stat` summed guest/guest_nice on top of user/nice
  (VM hosts overstated CPU by the guest share); `statfs` treated reserved
  blocks as used and reported `avail` as `free`; one unreadable save directory
  aborted the whole save sync; the process-event dedupe map grew for the life
  of the daemon; the IPv6 route metric was parsed as decimal from a hex file;
  the route cap kept arrival order and could drop the default route.
- **Store** — `DeleteDevice` removed only the device row, so save files,
  attachment blobs, audits and telemetry stayed forever (the DSN never enables
  `PRAGMA foreign_keys`); the chart/downsample paths summed container plumbing
  the agent marks `counted:false`; history queries capped with `ORDER BY ASC
  LIMIT` and returned a long window's oldest rows; duplicate-fingerprint
  detection scanned a TEXT column into `time.Time` and never marked anything;
  audit timestamps were the only non-RFC3339 values in the schema.
- **Remote access** — `Resize` dereferenced a nil terminal while ssh was still
  starting and panicked the root helper; an agent-side EOF never closed the
  browser socket, so a finished shell looked live forever; concurrent key
  injection was a lost update on `authorized_keys`; `root` could be requested
  as the session target despite the contract excluding it; the control link had
  no ping, so a half-open socket was reported connected for hours.
- **Dashboard** — `formatBytes` printed `1024.0 KB`; the docker log splitter
  broke JSON bodies containing a timestamp; measured zero disk/power was stored
  as "not reported"; "Load older" disappeared at half the stored total; alert
  thresholds used `>` while the meters used `>=` and CPU/disk numbers differed.

## Tests added

- `scripts/install_test.sh`: every passthrough variable must reach the detached
  run and must be read by the installer; auto-update disable disarms units and
  readiness stays quiet.
- `server/internal/crypto`: round trip, nonce freshness, tamper, wrong key,
  truncated input, key derivation.
- Store: device deletion across 13 tables, counted network rates, newest-slice
  history caps, duplicate fingerprint, RFC3339 audit timestamp.
- Server: device-existence oracle, legacy unit token, tunnel ping, terminal
  close on agent EOF, late docker results.
- Agent: guest-time exclusion, partition accounting, unreadable saves, bounded
  dedupe, hex IPv6 metric, default route survives the cap, resize while
  attaching, concurrent key injection, login-account allowlist.
- Web: byte-unit promotion, JSON log body untouched, measured zero preserved,
  pagination until the total, threshold boundary agreement.

## Note for the next change

The installer passthrough list is hand-written. The new test only checks names
the script reads; a new capability variable must be added to the list and the
test together.
