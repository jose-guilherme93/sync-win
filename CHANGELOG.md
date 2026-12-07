# Changelog

All notable, user-facing changes to SyncWin are documented here. The Release
workflow reads the section matching the version it is about to publish and uses
it as the GitHub Release body. A missing or empty section stops the release
before the image is built, so a tag always carries written notes.

Versions are decided by release-please: it reads the Conventional Commits on
`main` and opens a pull request with the next version and the section below.
`feat:` increases the minor version, everything else increases the patch
version, and a breaking change increases the major version. Merging that pull
request publishes the image and creates the tag.

## [0.19.3](https://github.com/jose-guilherme93/sync-win/compare/v0.19.2...v0.19.3) (2026-12-07)


### Bug Fixes

* **agent:** keep the device credential recoverable across a lost unit ([1eec934](https://github.com/jose-guilherme93/sync-win/commit/1eec9340e351bb3c4a441ccd575c65ef7ead8a1e))
* **agent:** recover a device whose unit or token file was lost ([7425e3f](https://github.com/jose-guilherme93/sync-win/commit/7425e3f96e5594ee89bd9550ff2b5381c9067927))

## [0.19.2](https://github.com/jose-guilherme93/sync-win/compare/v0.19.1...v0.19.2) (2026-12-07)


### Bug Fixes

* collapse the scoped and unscoped copy of a release note ([8c22a8b](https://github.com/jose-guilherme93/sync-win/commit/8c22a8b9c3f2a2e4516f07d51647ceb633bd9171))
* **server:** collapse the scoped and unscoped copy of a release note ([bd87338](https://github.com/jose-guilherme93/sync-win/commit/bd87338b1a768a03edbe60669c069c368a06ea90))

## [0.19.1](https://github.com/jose-guilherme93/sync-win/compare/v0.19.0...v0.19.1) (2026-12-07)


### Bug Fixes

* **server:** show each release note once ([27900c1](https://github.com/jose-guilherme93/sync-win/commit/27900c151241e274898974ab7daa51ebb0c00423))
* show each release note once ([2f66ad7](https://github.com/jose-guilherme93/sync-win/commit/2f66ad75a4c6cb973ff50a80cc5dc2aa7a7410d3))

## [0.19.0](https://github.com/jose-guilherme93/sync-win/compare/v0.18.0...v0.19.0) (2026-12-07)


### Features

* **server:** serve release notes from the shipped changelog ([971ffc6](https://github.com/jose-guilherme93/sync-win/commit/971ffc61d4bc67984e94407215277af7026c2e3e))
* **web:** add the What's new screen ([964139f](https://github.com/jose-guilherme93/sync-win/commit/964139fe7ed5d321a3d7ca445021958321097208))


### Bug Fixes

* **agent:** correct CPU, disk, save and route collection ([1c1f894](https://github.com/jose-guilherme93/sync-win/commit/1c1f894a376b92e18b4eefd11e1c627dd9acb7f0))
* **agent:** make remote sessions safe to resize and start concurrently ([0c0d6b3](https://github.com/jose-guilherme93/sync-win/commit/0c0d6b33f093f1ccc144eee1a1ef41c8be62f124))
* **installer:** keep operator choices through a detached install ([b691b3d](https://github.com/jose-guilherme93/sync-win/commit/b691b3dd4a295428507b58a3ba0435852237d120))
* **release:** wait out a behind release branch instead of stopping ([051c6a1](https://github.com/jose-guilherme93/sync-win/commit/051c6a1aba49037d3ceef50b0d4cfd013888bc1b))
* **release:** wait out a behind release branch instead of stopping ([51d0789](https://github.com/jose-guilherme93/sync-win/commit/51d0789194f6cf93d0b8a571592176f694945d60))
* **server:** accept a docker result that arrives after the request TTL ([dd9b209](https://github.com/jose-guilherme93/sync-win/commit/dd9b209daf88131f5200e0e4c87d48bc543c9408))
* **server:** answer the same for a missing device and another owner's device ([de916cd](https://github.com/jose-guilherme93/sync-win/commit/de916cd0e12983c3eaa7b2924a6a3149646ce1f7))
* **server:** close finished terminals and detect dead tunnels ([3d1363c](https://github.com/jose-guilherme93/sync-win/commit/3d1363cbb6a8139f3d02f4314b8cd651a88879ca))
* **server:** delete every row of a deleted device and keep the newest history ([ac179ec](https://github.com/jose-guilherme93/sync-win/commit/ac179ec732496f7820fa453601332dd6fabe5b10))
* **server:** keep the device token out of the legacy user unit ([5b8f0a4](https://github.com/jose-guilherme93/sync-win/commit/5b8f0a478369e284c634ad1f7c9785f26f7aff17))
* **web:** correct byte units, log splitting and measured zeros ([e784afa](https://github.com/jose-guilherme93/sync-win/commit/e784afaa4e93c361c108de731cf599439b6fc030))

## [0.18.0](https://github.com/jose-guilherme93/sync-win/compare/v0.17.2...v0.18.0) (2026-11-16)


### Features

* agent fleet screen, updater outcome reporting and storage charts ([a7af979](https://github.com/jose-guilherme93/sync-win/commit/a7af9793f1a2217e567aa1ad0664da503de03e9e))
* **live:** lease the fast collection cadence to someone watching ([c451092](https://github.com/jose-guilherme93/sync-win/commit/c451092a7699805b06f95b6a65a1ce5b9eadd21f))
* overview on a live series, and a terminal that says when it dropped ([56702dd](https://github.com/jose-guilherme93/sync-win/commit/56702dd844b3baa74a1bfa3a7df46bc51fcd064c))
* **telemetry:** compact /telemetry/series endpoint for dashboard charts ([9927488](https://github.com/jose-guilherme93/sync-win/commit/9927488a112eed36f69a947287ce6487e2af257e))
* **web:** a remote terminal that says when it dropped ([4cd9bf7](https://github.com/jose-guilherme93/sync-win/commit/4cd9bf7ff753034c88c604f4ada5e69fd2ac281c))
* **web:** overview on a compact series, with a smooth reveal and live mode ([8e05d6d](https://github.com/jose-guilherme93/sync-win/commit/8e05d6d62cbf14e6a60f84c3bf145674e076c94c))


### Bug Fixes

* **ci:** gate the release PR's steps, not its jobs ([04379ce](https://github.com/jose-guilherme93/sync-win/commit/04379ce11fa468ba30addc2960107ba09e18a3d0))
* **ci:** gate the release PR's steps, not its jobs ([e545ce2](https://github.com/jose-guilherme93/sync-win/commit/e545ce2f0f962c38627daa5292257fc5e9674d26))
* **ci:** keep the e2e teardown out of the release PR ([21256c9](https://github.com/jose-guilherme93/sync-win/commit/21256c944846ce28fcf90ae5c9164d9b9c0bd5e5))
* **ci:** keep the e2e teardown out of the release PR ([839dc2c](https://github.com/jose-guilherme93/sync-win/commit/839dc2c145eb3ce0986072dca1c26428f6d92306))
* **release:** bring main back into develop before opening the PR ([d0e375f](https://github.com/jose-guilherme93/sync-win/commit/d0e375f2c2d1f2342c812ad39a4a71b9384e6324))
* **release:** bring main back into develop before opening the PR ([2efc5cc](https://github.com/jose-guilherme93/sync-win/commit/2efc5cc3d2bc53153be124f78fa919a3b49348c6))

## [0.17.2](https://github.com/jose-guilherme93/sync-win/compare/v0.17.1...v0.17.2) (2026-11-16)


### Bug Fixes

* a remote-terminal update can no longer lock you out ([30360c3](https://github.com/jose-guilherme93/sync-win/commit/30360c3a4a99426fb45043763df82d1c807d7c1a))
* **agent:** run an update outside the terminal whose agent it restarts ([fa428c4](https://github.com/jose-guilherme93/sync-win/commit/fa428c457fc219bbc056ca1c1941f7f77ad78320))
* **ci:** mark the release PR as released after publishing ([abb2aba](https://github.com/jose-guilherme93/sync-win/commit/abb2aba89479eab0b7136b8a59236c494fd6354c))
* **ci:** mark the release PR as released after publishing ([af9dea5](https://github.com/jose-guilherme93/sync-win/commit/af9dea57e46984bc212235858932534ae7576f5b))
* **installer:** restore the previous unit and detach from the session ([1bccfa4](https://github.com/jose-guilherme93/sync-win/commit/1bccfa4aec20b25e101d3101a7e5736b3293e0c5))
* **remote-access:** host sessions in the helper so an update cannot drop them ([7dee833](https://github.com/jose-guilherme93/sync-win/commit/7dee833077e70b8a237df82e725624e408864fe6))

## [0.17.1](https://github.com/jose-guilherme93/sync-win/compare/v0.17.0...v0.17.1) (2026-11-16)


### Bug Fixes

* **agent:** render unit placeholders so the updater can repair units ([40686c5](https://github.com/jose-guilherme93/sync-win/commit/40686c58eaf5b29353eefa6de1270268d3095377))
* **ci:** pin release-please to main so it can bound its walk ([86da81a](https://github.com/jose-guilherme93/sync-win/commit/86da81ae1ba896424759a2dec968bb444ce02127))
* **ci:** pin release-please to main so it can bound its walk ([6fc7a06](https://github.com/jose-guilherme93/sync-win/commit/6fc7a0612644a91e0ca00f2ca660fdc250a989eb))
* per-core CPU share, full pid, unit refresh and disabled actions ([b37df9f](https://github.com/jose-guilherme93/sync-win/commit/b37df9fa77cbb9a9c4d031f3337b6512685ae714))
* **processes:** per-core CPU share, full pid, honest disabled actions ([763ec28](https://github.com/jose-guilherme93/sync-win/commit/763ec2849e3915b3a82f2c9132508202bb44c4c1))

## [0.17.0](https://github.com/jose-guilherme93/sync-win/compare/v0.16.1...v0.17.0) (2026-11-11)


### Features

* implement processes tab backend ([88a52fd](https://github.com/jose-guilherme93/sync-win/commit/88a52fde60adc4a28f0e915ab6fc04ff81915bb9))
* implement Processes tab web UI (variant A + tree toggle) ([5f3fd04](https://github.com/jose-guilherme93/sync-win/commit/5f3fd04db4298e26e0c03816ec4f0f26edd51cc5))
* **network:** let the operator arrange the panels ([b673d72](https://github.com/jose-guilherme93/sync-win/commit/b673d72c76ab6a93e5391f4080ccc0fe13d0afc4))
* **network:** let the operator arrange the panels ([1a0d465](https://github.com/jose-guilherme93/sync-win/commit/1a0d4656812888d1a9e86a60bc5381c736fde8fc))
* **network:** open a stat tile into a live inspector ([28eaf89](https://github.com/jose-guilherme93/sync-win/commit/28eaf89d81778cac2d6ccc712b72d419fefa6485))
* process diagnostics and a network inspector from feat/terminal-tabs ([c681119](https://github.com/jose-guilherme93/sync-win/commit/c681119e88c47ead99759d9bb8b1b9900a2b2a09))
* Processes tab — live table, tree, kill actions, history ([9741c7e](https://github.com/jose-guilherme93/sync-win/commit/9741c7ed3f5801437677cb92099e42e256a5d6b6))
* **processes:** diagnose the machine with states, identity and detail ([e276fba](https://github.com/jose-guilherme93/sync-win/commit/e276fbafd50dcdb059429ea9a6841fcf8443372b))
* **processes:** live table, guarded signals, process history and IO ([a1f6ca5](https://github.com/jose-guilherme93/sync-win/commit/a1f6ca5637ab206bf6a1709e27bcd4a975a44c9d))


### Bug Fixes

* **agent:** collector edge cases and updater timeouts ([a70c78f](https://github.com/jose-guilherme93/sync-win/commit/a70c78fb56a2a30b2e92e544566e990510079d9d))
* **ci:** clear lint findings and follow the new toolbar in e2e ([515e660](https://github.com/jose-guilherme93/sync-win/commit/515e6609ddc23d51c14457ce697045352959792e))
* **ci:** context-aware retention deletes and test shadowing ([0b9ba3a](https://github.com/jose-guilherme93/sync-win/commit/0b9ba3afe04e49e54f658cffc7160d129faba5a2))
* **ci:** context-aware store calls and case-insensitive e2e check ([f3e45a1](https://github.com/jose-guilherme93/sync-win/commit/f3e45a148f8362a1c00b15d56b8ae6d01da54a67))
* clear golangci findings in the process collector ([f5adc56](https://github.com/jose-guilherme93/sync-win/commit/f5adc56c21a722a3f24ccb32ea259aa7ad5ea78b))
* gofmt the process store and handler after the merge ([3238bbe](https://github.com/jose-guilherme93/sync-win/commit/3238bbeb3d08abe9d28e44c92921b807677117f5))
* harden SyncWin process mutation guard and cross-lane contract ([bc47da7](https://github.com/jose-guilherme93/sync-win/commit/bc47da7add2ecc6d78282aff557a27d14679fa1f))
* **web:** draw the chart skeleton as an area, not a bar chart ([1f3927d](https://github.com/jose-guilherme93/sync-win/commit/1f3927d68a1a1c2d4506a32ea62fdf336ad2e897))
* **web:** draw the chart skeleton as an area, not a bar chart ([ffcdd61](https://github.com/jose-guilherme93/sync-win/commit/ffcdd613b4d2e7b4ff985137279ea2198dfff364))

## [0.16.1](https://github.com/jose-guilherme93/sync-win/compare/v0.16.0...v0.16.1) (2026-10-31)


### Bug Fixes

* **web:** the account and notification menus could not open ([eb7868b](https://github.com/jose-guilherme93/sync-win/commit/eb7868b33c9b095a1a2fe5c94a14209a42d76905))
* **web:** the account and notification menus could not open ([7305545](https://github.com/jose-guilherme93/sync-win/commit/730554587446588aec7485199c0ac1cbe39c2232))

## [Unreleased]

## [0.16.0] - 2026-10-30

### Changed

- **Docker images are manageable from the dashboard.** A new Images tab lists
  every image with size, age and how many containers use it, pulls a reference,
  shows the engine's own inspect payload, and removes an image (forced when a
  container still uses it). Pull and remove need `allow_docker_images` on the
  device; list and inspect only need `allow_docker_read`.
- **The device charts open populated, and loading looks like loading.** The
  live window used to wait for the poll to accumulate samples, so a device with
  weeks of history in SQLite showed "no samples" for the first ten seconds; the
  live window is now seeded from the database and the poll is layered on top.
  While a chart's first fetch is in flight it shows a shimmering placeholder
  instead of the empty message, and the fleet list does the same before the
  first devices answer.
- **Live behaves like a realtime stream, the way Beszel's one-minute chart
  does.** Entering Live starts clean: the first sample appears at the right edge
  and the last minute fills leftward as it arrives, with the axis anchored on the
  newest sample so the line always touches the right edge. Live no longer
  replays stored history or draws every point of the session squeezed into a
  minute-wide axis. Its line is drawn with straight segments and a dot per
  sample, so a change is visible at the sample where it happened instead of
  being smoothed into a hill by the spline used on the wider ranges.
- **Telemetry now lands every two seconds by default.** A one-minute live chart
  at a ten-second cadence had six chances to show a change; the agent can report
  as often as every two seconds, so a new device stores a sample every two
  seconds and the agent adopts that cadence from the device settings. The
  dashboard polls at that cadence only while the live window is open — every
  other range reads stored history and does not need it. Choose 2, 5, 10, 30 or
  60 seconds per device in Settings.
- **The dashboard has no emoji.** Emoji in empty states, the user menu,
  notifications, toasts and close buttons are replaced by the shared stroke icon
  set in the project's mint, so a screen says the same thing in the same visual
  language.
- **A device's agent version is visible, and an outdated one says so.** The
  header shows `agent 0.11.1 · update` when the device is behind the binary the
  server ships. An older agent keeps working; the badge explains why a newer
  panel can come up empty.
- **Wireless radios are reported even when the kernel keeps no legacy stats.**
  The collector read only `/proc/net/wireless`, which modern drivers leave empty,
  so a laptop on Wi-Fi looked like a machine with no radio. The interface scan
  (sysfs) now always reports the radio, with the signal from `iw` when it is
  installed. Agent 0.11.2.
- **A device is a screen of its own.** Home is now the whole fleet: the sidebar
  carries Home, Alerts, Findings, Reports, Notifications and Settings, and never
  a device menu — not even a disabled one. Opening a device hides the sidebar,
  puts its identity and a `Home` back button in the header, and turns every
  section into one horizontally scrollable tab row (hardware · system · access).
  The redundant "Devices" entry is gone, because Home is that list.

- **The dashboard is opened with a token, not an account.** `SYNCWIN_ACCESS_TOKEN`
  (32 characters or more, generated with `openssl rand -hex 24`) is now the only
  credential. It is read from `.env`, compared in constant time against its
  digest, and never written to the database; the sign-in screen is a single
  field. There is no registration, no email, no password and no recovery flow.
- **The sign-in screen is part of the dashboard.** It uses the same tokens as the
  rest of the shell and the topology glow — a mint radial over the dot grid —
  instead of the old blue card that belonged to no other screen.
- A server without a usable token answers `503` naming `SYNCWIN_ACCESS_TOKEN`
  rather than pretending the token was wrong, and agents keep syncing with their
  own device tokens while the dashboard is locked.
- `SYNCWIN_ENABLE_REGISTRATION`, `SYNCWIN_ADMIN_EMAIL`, `SYNCWIN_ADMIN_PASSWORD`
  and `SYNCWIN_DEV_TOKEN` are gone. An existing install keeps its devices: the
  single owner row and the sessions that reference it are reused.
- **The dashboard has a mark of its own.** A favicon, a 180 px app icon and a
  sidebar/login lockup: an outlined node and a filled node joined by a transfer
  path, mint on the dark surface. The mark is one SVG in `currentColor`, so the
  same geometry serves the tab, the app shell and the README without a second
  drawing.

## [0.15.2] - 2026-10-30

### Fixed

- **Release images sign the agent again.** The Docker build layer for the agent
  is cached by BuildKit without the signing secret's content, so the images
  from 0.13.x through 0.15.1 shipped an empty `sync-win-agent.sig`. Every
  updater failed closed at the signature endpoint. The release build now
  invalidates that layer with the commit SHA, requires `AGENT_UPDATE_KEY`, and
  fails instead of publishing an unsigned image.
- **The agent is now 0.11.1.** A device installed from an unsigned image has no
  public key to verify an update, so it needs one manual binary replacement
  (`/api/agent/download` → `/usr/local/bin/sync-win-agent`, then restart the
  service). After that, auto-update works normally. A fresh install from 0.15.2
  is signed and updates without intervention.

## [0.15.1] - 2026-10-30

### Fixed

- **The topology agent now reaches devices that were already enrolled.** The
  0.15.0 image contained the new Tailscale collector but still advertised agent
  `0.10.0`, so the updater compared `0.10.0` with `0.10.0` and never downloaded
  it. The agent is now `0.11.0` and the collection contract `1.9.0`; a device on
  `0.10.0` updates on its next check and can read the tailnet. A fresh install
  from the 0.15.0 image was unaffected.

## [0.15.0] - 2026-10-30

### Added

- **A network map for every device.** The new **Topology** screen draws the
  networks a device belongs to — each local segment and each overlay — with the
  nodes the device can see. The device sits in the middle, every network hangs
  off it as a hub, and the members sit around their hub.
- **Tailscale is part of the map.** The agent reads the tailnet from the
  daemon's local API socket (world readable on a default install, no root and no
  `tailscale` binary), so the map shows the tailnet name, every peer, its OS, its
  overlay address, whether the path is direct or relayed, tags, exit-node status
  and when it was last seen. Offline peers stay on the map, greyed out.
- **The local segment comes from the kernel.** ARP and NDP neighbours are grouped
  by interface, deduplicated, drawn with their MAC vendor, and the gateway is
  shown once as the way out to the internet. Another SyncWin device on the same
  segment or in the same tailnet is recognised and can be opened from the map.
- **The map is interactive.** Drag a node to pin it, scroll to zoom, drag the
  background to pan, reset the view, and click any node or network for a detail
  drawer with addresses, state, path, tags and members.
- **Honest about what it cannot see.** A LAN member is only a device this host
  has exchanged traffic with recently, never the result of a scan; WireGuard and
  other root-owned tunnels are named instead of hidden; an unreadable Tailscale
  socket is reported as an error instead of an empty peer list.
- The Network screen links to the map, and the map refreshes whenever it opens
  and once a minute while it stays open.

## [0.14.1] - 2026-10-28

### Fixed

- **Telemetry charts plot time, not samples.** A window with only a few
  samples no longer stretches them across the whole card. Every point sits at
  its real timestamp inside the selected window, so a fresh chart grows from
  the left as data arrives, gaps stay where they happened and a device that
  reported for ten minutes of an hour shows ten minutes of line, not an hour
  of invented slope. The spline overshoot that drew a peak at the start of a
  series is gone as well.
- **Every plot shares one look.** The Overview, the Network traffic chart and
  the detailed System tab now draw filled areas with Beszel's chart palette
  (blue CPU, green memory, orange temperature and disk writes, pink upload),
  round time ticks, horizontal-only grid lines and one dark tooltip.

## [0.14.0] - 2026-10-22

### Added

- **The Network screen answers the three questions an operator actually asks.**
  It now shows the traffic of each link over one hour, 24 hours or seven days
  (read from the server, not from a ten-minute memory buffer), the health of
  the stack, the IP configuration, the neighbours on the segment and what is
  reachable from outside.
- **Per-interface traffic history.** The server keeps one sample per interface
  per minute, rolled up into five minute buckets after two days. The global
  telemetry history only has the summed rate, which cannot say which link was
  slow.
- **Packet level health** from the kernel: the share of retransmitted packets
  with a per-second rate, the socket table by state, and the conntrack usage
  against its limit.
- **The network topology of the device:** the default gateway, the resolvers,
  the routing table, the neighbour table, the radio quality of the wireless
  links and the tunnels.
- **The state of the host firewall** (ufw, firewalld, nftables), so a device
  with an exposed port can be checked without leaving the dashboard.
- **The container links are visible now.** They used to be dropped at the
  source, which hid the bridge that was carrying the traffic. They are
  reported and clearly marked as outside the totals, so the fleet numbers do
  not change.

### Changed

- **Every interface carries more than counters:** its kind (physical, wireless,
  tunnel, bridge, container, loopback), the driver behind it, the duplex, the
  carrier changes and the hardware level counters that separate a congested
  network from a broken cable.
- **The notifications only interrupt when there is something to act on.** A
  device that comes back online is recorded in the inbox and in the bell, but
  it no longer raises a toast: the alert stack was filling with good news.
  Only the events the catalogue marks as needing attention interrupt, and only
  while the dashboard is open — the history the dashboard reads when it opens
  is never replayed as a pile of popups.
- **The alerts lead somewhere.** Clicking a toast or a bell row opens the
  device the event is about, the stack moved to the bottom right so it stops
  covering the device readings, three alerts are shown at a time with a link
  to the rest, and the history is grouped by day.
- The device agent is now version **0.10.0** and the collection contract
  **1.8.0**. A device on an older agent keeps working: it reports fewer
  fields, and the screen says what is missing instead of showing zeroes as
  facts.

### Fixed

- **A device that came back was left invisible.** The anti-flap window
  dropped the "back online" notice when another one had been recorded a few
  minutes earlier, so the alert stayed open in the history and the device
  that recovered was never reported. The recovery notice is now recognised as
  the resolution of an alert and is never swallowed.

## [0.13.2] - 2026-10-21

### Fixed

- **Main cannot be released with a red CI.** The Release workflow now starts
  from a successful CI run on the merge commit instead of the push itself, so a
  failing test blocks the image and the tag. `main` is protected: changes go
  through a pull request with every CI check required, administrators included.

## [0.13.1] - 2026-10-21

### Fixed

- **The browser suite follows the chart-first Overview.** Its live-data checks
  still read the vitals cards that 0.13.0 removed, so the end-to-end job failed
  after the release; the checks now assert the Performance chart's CPU series
  and keep the liveness regression on the topbar and fleet row.

## [0.13.0] - 2026-10-20

### Added

- **The Processes tab can diagnose the machine, not just rank it.** A full
  state tally (total, running, sleeping, disk-sleep, stopped, zombie, threads)
  sits above a sortable, searchable table of the reported top consumers plus
  every stopped and zombie row. Rows carry PID/PPID, user, command, state,
  CPU share, RSS and virtual memory, threads and age; selecting one opens the
  full command and an explanation of its state. The agent now reads one
  `/proc/<pid>/stat` per process (cheaper than the old comm+status+stat pass)
  and enriches only the rows it sends, with caps declared in the contract.
- **The device Overview is a full dashboard.** The Performance chart
  plots CPU, memory and temperature with toggles, a percentage axis, a right
  temperature axis, time ticks, hover values, and a legend with each series'
  last/average/min/max; Network and Disk I/O get their own charts with the same
  numbers. Load and cores, storage, interfaces, top processes and system facts
  close the page. Disk I/O history is honest about being live-only: the
  downsampled ranges do not aggregate it.
- **Development sign-in without the login screen.** `make dev` bootstraps
  `demo@sync-win.local` / `sync-win-demo-password` and a fixed
  `SYNCWIN_DEV_TOKEN`; the dashboard trades the token for a normal session
  cookie, so the sign-in form is skipped. The server ignores the token unless
  `SYNCWIN_ENV=development` and it never creates an account.
- **A tab per terminal session in Remote access.** Up to six SSH sessions can
  be open at once, each in its own tab with its own account, ticket and
  connection. The tab strip has a `+` control, each tab is named after the
  program running in it (btop, vim, ...) and falls back to the account name, and
  closing one tab ends only that session. Switching tabs keeps every session
  alive, and a refused session reports why it never connected — including the
  device already serving its six — inside its own tab instead of replacing the
  screen.

### Fixed

- **Scrollbars match the dark theme.** Every scroll container — pages, panels,
  drawers, log viewers — uses a thin, rounded, low-contrast thumb instead of the
  browser's light bar. The terminal's own xterm slider uses the same muted range.
- **Remote access works when the dev dashboard is opened by IP or a Tailscale
  name.** The terminal WebSocket only accepted the Vite proxy's rewritten Host
  and the localhost CORS origins, so a LAN browser got "The session connection
  failed". Development now also accepts the Origin the browser reports;
  production keeps the explicit Host/CORS check.

### Changed

- **The fleet landing is a Termix-style host list.** Each device row shows CPU,
  RAM and disk as inline percentage bars, with status, OS, last-seen and the
  alert chip on the same line. The KPI wall, the per-row sparklines and the
  recent-alerts column are gone; the alert count in the summary links to
  Alerts, and detailed charts remain on the device Overview.
- **The Remote access screen is organized around the terminal.** The session
  audit moved into a scrollable side panel that matches the terminal's height,
  so it can no longer grow the page, and the fixed device actions (restart
  agent, package updates, reboot) moved to Device settings → Maintenance.
- **The full test device supports real Remote access sessions.** The Ubuntu
  container now ships sshd, a `devuser` account and the remote-access helper,
  and its local policy allows that account, so `make dev-agents-full` is enough
  to open live terminals. The image is rebuilt on every run; a stale image had
  silently skipped a Dockerfile change.
- **The browser suite no longer creates an account per run.** It signs in as
  the fixed development account, reuses one device record, and deletes it on
  exit, so running `make test-e2e` leaves the dev fleet unchanged.

## [0.12.0] - 2026-10-19

### Changed

- **Docker screen rebuilt** to match the rest of the dashboard: tiles for
  running, stopped, paused and images, and a searchable container list with
  state filters. Clicking a container opens a large side panel that slides in
  from the right with focused tabs: Overview, Stats (live CPU, memory, network
  and disk), Logs, Terminal and Config. Compose and cleanup are top-level tabs
  instead of hidden sections.
- **The container list is live.** The screen subscribes to the server's Docker
  state stream, and Refresh asks the device for a fresh list instead of
  re-reading a snapshot that can be a minute old.
- **Container actions answer in about two seconds.** The agent drains the Docker
  request queue on its own two-second poller rather than waiting for the
  telemetry cycle, and a failed command states the device's reason.
- **Pause/unpause and kill** join the existing start/stop/restart/remove actions.
  Paused containers now show a Resume action instead of an unusable Start.
- **Container overview and configuration** in the side panel: live metrics,
  health, ports, networks and mounts on Overview; platform, restart policy,
  limits, entrypoint/command and labels on Config. Environment variables are
  never sent, and credential-looking command arguments and labels are masked.
- Paused containers are shown as needing attention on the device instead of
  offering start/restart buttons that Docker would reject.

### Fixed

- Published container ports now appear. The agent decoded the Engine's
  `PrivatePort`/`PublicPort` keys into underscore-tagged fields, so every port
  arrived as zero and the screen showed "no ports".
- A compose scan now reports "no compose project found" when the device simply
  has none, instead of an error caused by a `null` reply or a duplicate empty
  state next to a real error.
- Disabled Docker mutations now answer 403 with "docker mutations are disabled on this server"
  instead of a masked 503 "internal server error".
- A completed container list now refreshes the cached snapshot, so the screen
  that requested it, the next screen that opens, and every live subscriber see
  the same state after an action.

## [0.11.0] - 2026-10-18

### Added

- **Notification center** under Administration: a full inbox with event and
  device filters, unread-only, mark one or all as read, and a link to the
  device. The bell now shows a preview and opens the center; the old settings
  modal is gone.
- **Per-event in-app preferences.** The in-app channel can be enabled or
  disabled and each event type can be included or excluded from popups. Events
  excluded from popups still appear in the inbox.
- **Sound preferences.** Beep, chime, pulse or silent, with volume and a preview
  button. The choice is stored on the server with the account, so it follows the
  browser and applies to the next notification immediately.
- **Server event catalog** (`GET /api/notifications/events`) with the label,
  description and severity of every event, shared by the in-app, Telegram and
  webhook preferences.
- Mark-all-read uses a server-side flag, so it also covers notifications older
  than the page the browser has loaded.

### Fixed

- Disabling in-app alerts and changing the sound previously had no effect: the
  dispatcher recorded and broadcast every event before provider filtering, and
  the toast read a localStorage value that the settings modal never updated.
- The first notification could be silent because every toast created a new
  `AudioContext` before a user gesture; the app now uses one shared context,
  unlocked on the first interaction.

## [0.10.2] - 2026-10-18

Release-process release. The runtime is the same as 0.10.1.

### Changed

- Every release now has written notes in `CHANGELOG.md`. The release workflow
  publishes that section as the GitHub Release body and refuses to publish an
  image without it.
- Backfilled the notes for 0.10.0 and 0.10.1, which previously contained only a
  Full Changelog link.

### Highlights shipped in 0.10.x

- **Live device screens.** Status and telemetry now follow the device poll on
  every screen. The heartbeat poll is a fixed 10s and no longer depends on the
  chart window, so a 7-day view cannot make a healthy device look stale. Manual
  refresh updates the heavy detail too, and switching devices resets the live
  series.
- **Application logs in Settings.** The log viewer is filled in (it was empty
  because application logs carry no owner), receives new entries over SSE
  instead of polling, and can trace a request by `request_id` or
  `correlation_id`.
- **Log settings at runtime.** Persistence level, console level and retention
  can be changed without a restart and survive a restart.
- **Telemetry retention in Settings.** Raw, 1-minute, 5-minute and 1-hour
  windows are editable on the same screen; the API now uses the documented
  `resolution_*` field names.
- **Persistent alert acknowledgements.** An acknowledgement survives a reload
  and follows the account across browsers. The identity is the rule, not the
  reading, so "CPU 92%" stays acknowledged when the next sample reads 95%.
- **CPU clock and core voltage** on the CPU & Thermal screen when the host
  exposes them.
- **Agent housekeeping.** Lynis availability is logged once per change instead
  of every cycle, routine telemetry is logged once a minute, installer backups
  and LEM-era units/binaries/directories are removed automatically, and a stable
  fingerprint lets the server adopt a machine-less device record instead of
  creating a duplicate.
- **Lower telemetry cost.** The Docker container list is sampled once a minute
  and stored once per device in its own column. A normal sample drops from about
  13 KB to about 3 KB.

## [0.10.1] - 2026-10-18

Patch release. Supersedes 0.10.0 and is the recommended build.

### Fixed

- The agent updater's cleanup commands are bounded by a 10-second context. This
  was the lint failure in the 0.10.0 CI run; it has no user-facing behaviour
  change.

### Included from 0.10.0

- Application logs in Administration → Settings, with filters, request tracing
  and a live SSE tail.
- Runtime log persistence level, console level and retention.
- Telemetry retention in Settings.
- Persistent alert acknowledgements.
- CPU clock and core voltage.
- Live status and telemetry on every device screen.
- Agent log-noise reduction, automatic cleanup of old install remnants, and
  fingerprint adoption.
- Docker container sampling that cuts normal telemetry from about 13 KB to
  about 3 KB.

## [0.10.0] - 2026-10-18

### Added

- **Application logs screen** under Administration → Settings: level, category,
  device, time-window and search filters; request and correlation identifiers;
  and a live Server-Sent Events tail instead of a five-second page reload.
- **Global log settings**: persistence level, console level and retention days,
  applied immediately and persisted across restarts.
- **Telemetry retention in Settings**: raw hours, 1-minute, 5-minute and 1-hour
  retention windows for the account's devices, with the server's validation
  message shown when a value is rejected.
- **Persistent alert acknowledgements** per account, with restore; the alert id
  is the rule (`cpu`, `disk:/`, `net:eth0`, …) rather than the rendered value.
- **CPU clock and core voltage** on the CPU & Thermal screen when cpufreq or a
  labelled hwmon CPU rail is available.
- **Live device screens**: the polled summary is merged into the detail payload,
  so status and telemetry stay current on every screen; the manual refresh also
  refreshes the heavy detail.
- **Agent fingerprint command** and installer integration; the server adopts a
  machine-less device record when the fingerprint matches.
- **Automatic agent housekeeping**: routine journal noise reduced from about 18
  lines per minute to one, installer `.bak`/`.rollback` files removed, and
  LEM-era units, binaries, directories and user cleaned up (the old policy is
  migrated first).
- **Docker container sampling** once a minute, stored in a dedicated column so
  telemetry rows no longer carry the container list.

### Fixed

- The log viewer was empty for every account because application logs carry no
  owner; it is now the fleet-wide operator view, while per-device journal logs
  remain scoped to the device owner.
- The retention API returned `1m_days`/`5m_days`/`1h_days` while the UI and
  documentation used `resolution_*`; saves silently failed validation.
- The log SSE stream emitted the level as a number instead of a string.
- The selected device rendered a frozen detail snapshot, which made the topbar
  report `stale` while Home reported `online`; the chart range also controlled
  the heartbeat poll.
- Switching devices on CPU, Memory, Storage, Network or Sensors mixed the two
  devices' sparkline series.
