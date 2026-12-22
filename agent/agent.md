# Agent Component Documentation

The OpenLabStats Windows agent runs as a service on lab computers and tracks software usage through WMI event subscriptions and process monitoring.

## Overview

The agent:
1. Subscribes to WMI process start/stop events
2. Tracks foreground window changes
3. Normalizes software names (PE metadata + mapping file)
4. Filters out system/service accounts (`SYSTEM`, `DWM`, `NT SERVICE`, etc.)
5. Exposes Prometheus metrics for scraping
6. Registers with central server for fleet management

## Key Packages

### `internal/metrics/prometheus.go`

Defines all Prometheus metrics exposed by the agent:

| Metric | Type | Labels |
|--------|------|--------|
| `openlabstats_app_usage_seconds_total` | Counter | app, exe, category, user, hostname |
| `openlabstats_app_foreground_seconds_total` | Counter | app, exe, category, user, hostname |
| `openlabstats_app_launches_total` | Counter | app, exe, category, user, hostname |
| `openlabstats_app_active` | Gauge | app, exe, category, user, hostname |
| `openlabstats_privilege_elevations_total` | Counter | app, exe, category, user, hostname |
| `openlabstats_user_session_active` | Gauge | user, hostname |
| `openlabstats_user_session_duration_seconds` | Gauge | user, hostname |
| `openlabstats_user_session_logins_total` | Counter | user, hostname |
| `openlabstats_user_session_seconds_total` | Counter | user, hostname |
| `openlabstats_device_info` | Gauge | hostname, os_version, os_build, domain |
| `openlabstats_installed_software_info` | Gauge | name, version, publisher, hostname |
| `openlabstats_foreground_idle_seconds_total` | Counter | hostname |
| `openlabstats_session_helpers_connected` | Gauge | hostname |
| `openlabstats_session_helpers_desired` | Gauge | hostname |
| `openlabstats_session_helper_spawn_failures_total` | Counter | hostname |
| `openlabstats_session_helper_exits_total` | Counter | hostname |
| `openlabstats_session_helper_samples_rejected_total` | Counter | hostname |

`foreground_idle_seconds_total` is time a foreground window was present but the
user had been idle past the idle threshold (not credited to any app).
`session_helpers_connected` is the number of session helpers delivering fresh
samples. Compare it with `session_helpers_desired`, the number of *attached*
sessions that should have one — not with `user_session_active`, which also
counts disconnected and Fast-User-Switched-away sessions that correctly get no
helper. When desired > connected, the counters say why:

- `session_helper_spawn_failures_total` rising — the helper can't be launched
  (`CreateProcessAsUser` / `launchctl asuser` failing; the error is in the log).
- `session_helper_exits_total` rising fast — helpers start and die (normal
  exits happen only at logoff or session switch).
- `session_helper_samples_rejected_total` rising — helpers run, but the
  foreground PID they report fails the session-ownership check, so every
  sample is dropped.
- none rising — the helper is alive but silent.

### `internal/monitor/wmi.go`

WMI event subscription for process tracking:
- Subscribes to `Win32_ProcessStartTrace` and `Win32_ProcessStopTrace`
- Filters processes using `excludePatterns` config
- Tracks process user via `Win32_Process` and token lookup
- Emits events via callbacks: `OnStart`, `OnStop`, `OnElevated`

### `internal/monitor/elevation.go` / `elevation_windows.go` / `elevation_darwin.go`

Privilege-elevation detection. `elevation.go` holds the pure, platform-agnostic
decision logic (unit-tested on any OS); the platform files supply the actual
process-token / process-owner lookups.

**Windows** (`elevation_windows.go` + `findElevationBoundary` in
`elevation.go`): on each process start event, opens the process token with
`PROCESS_QUERY_INFORMATION` (not the newer `PROCESS_QUERY_LIMITED_INFORMATION`
— real-hardware testing showed `OpenProcessToken` failing on ordinary,
still-running processes with the limited right) and reads
`TOKEN_ELEVATION_TYPE`. Only `TokenElevationTypeFull` (the elevated half of a
UAC split token) counts — `Default` tokens (built-in Administrator, SYSTEM,
UAC-off machines) are always-elevated without a consent event and are
ignored.

A process created without a different token simply reuses its parent's token
object, so its own `TokenElevationType` reports the identical `Full` value —
indistinguishable from a fresh UAC consent by looking at the type alone.
`findElevationBoundary` walks up from the parent looking for the first
ancestor that is *not* Full, proving a genuine new consent happened
somewhere along the way; if every ancestor up to `maxAncestorHops` is Full,
it's ordinary inheritance, not new. A one-hop check isn't enough: real
hardware rejected a genuinely UAC-approved process (`procType` Full, a live
`consent.exe` fired moments before) because WMI's reported immediate parent
was *also* Full — a conpty/terminal-hosting indirection put one more
purely-inherited hop between the elevation and its true origin than the
check accounted for. If the ancestor chain becomes unreadable before
resolving either way, the launch is still counted (favor visibility) — a UAC
split token keeps the original user's identity, so attribution doesn't
depend on this walk succeeding.

**Pseudo-console hosts never count**, even though they're genuinely
Full-token: elevating a shell inside Windows Terminal spawns both
`OpenConsole.exe` (the conpty host) and the shell itself as siblings under
the same parent PID, and the ancestor walk correctly finds both to be
genuine new consents — but that's one user action, not two. `conhost.exe`
is the pre-Windows-Terminal equivalent. See `isIncidentalConsoleHost` in
`elevation.go`; same idea as macOS's `isIncidentalSetuidTool`, different
reason (there it's "always privileged regardless of intent", here it's
"not the thing the user actually chose to run").

**This check runs inside `processStartEvents` (`wmi.go`) before the
exclude-pattern filter, not after.** The most common UAC targets are
terminals and shells — `cmd.exe`, `powershell.exe`, `pwsh.exe`,
`WindowsTerminal.exe` — and every one of those is in the default
`agent.yaml`'s exclude list, since a terminal window isn't "app usage" worth
tracking. Checking elevation after that filter meant elevating `cmd.exe`
produced nothing at all: confirmed on real hardware, the first time this
code ran against an actual UAC prompt. Same fix, same reasoning, as the
macOS side below.

**macOS** (`elevation_darwin.go` + `findEscalatingAncestor` in `elevation.go`):
on each poll cycle, a newly-started process running as uid 0 is a genuine
escalation (`sudo`, an admin AppleScript, an installer's root helper) if
*any* ancestor up the process tree is non-root; a chain that terminates at
launchd/init without ever finding one is an ordinary root-owned tree (a
daemon's own child), not a new escalation. Unlike Windows, `sudo` fully
replaces the process owner with root, so the elevated process can never be
attributed to a human — attribution comes from the first non-root
**ancestor's** owner instead, and if the chain becomes unreadable there is no
one to attribute to, so the launch is *not* counted (the opposite bias from
Windows).

The walk can't stop at the immediate parent: modern `sudo` (1.8.15+,
including macOS's) forks an internal "monitor" subprocess that calls
`setuid(0)` *before* it execs the target command, so the immediate parent of
a `sudo`'d process is sudo's own already-root plumbing, not the invoking
shell. A one-hop check treats every real `sudo` invocation as "a root process
forked by another root process" — exactly the case meant to be excluded —
and silently counts nothing. This was found by a real `sudo sleep` going
completely uncounted in CI: the process was observed and evaluated, just
rejected by the one-hop version of this check (`counted: false` in the debug
log, with a root ppid one hop up). `findEscalatingAncestor` is bounded to
`maxAncestorHops` (8) and guards against a self-referential ppid, so it can't
loop forever on a malformed process tree.

This check runs inside `currentSnapshot()`'s per-PID loop *before* the usual
exclude/system-path filtering, because the most common escalation targets
(`sudo softwareupdate`, `sudo launchctl`, `/usr/sbin/*`, `/usr/bin/*`) are
exactly the paths that filtering treats as noise for usage tracking.

**Incidental setuid tools never count**, even though their uid/parent shape
is otherwise indistinguishable from a genuine escalation: `ps`, `top`,
`traceroute(6)`, `at`/`atq`/`atrm`/`batch`, `crontab`, `quota`, `newgrp` ship
setuid-root on macOS purely as an implementation detail and run that way on
*every* invocation regardless of intent — unlike `sudo`/`su`/`login`, running
one isn't a deliberate request for elevated access. Found via a CI
diagnostic step's own `ps -eo ...` call getting counted as a real elevation,
attributed to whoever happened to run it. See `isIncidentalSetuidTool` in
`elevation.go`; the list is deliberately hardcoded rather than reusing the
per-deployment exclude-patterns config, since it's a fixed OS-level fact, not
a site preference.

"is this new?" for elevation purposes is tracked in a separate map
(`elevatedSeen`), not `prevPIDs`: an escalation target living under an
excluded path (`/bin/sleep`, say) is never present in `prevPIDs` at all,
which would make it look "new" on every single poll for its entire
lifetime — re-firing `OnElevated` once per second instead of once at genuine
start. This was a real bug, caught by
`TestPollWatcherCountsElevationOnceAcrossMultiplePolls`.

**macOS requires the agent to run as root.** `proc_pidinfo(PROC_PIDTBSDINFO)` —
what `getProcBSDInfo` calls — only succeeds for a process the caller owns or
when the caller is root; an unprivileged caller gets `ok=false` for *any*
other user's process, root's included (see
`TestGetProcBSDInfoCrossUserRequiresRoot`). This isn't a gap in production —
the agent already runs as root via a LaunchDaemon, which is also why it can
see every user's app usage on a shared lab Mac in the first place — but it
means an agent run unprivileged (ad hoc local testing, a misconfigured
install) silently detects zero elevations, the same way it silently misses
other users' usage. This cost real debugging time once: a CI smoke test
running the agent unprivileged saw a genuine `sudo` command produce nothing
at all, no error, no log line — see `root0Seen` in `currentSnapshot`'s debug
logging, a cheap field signal for exactly this failure mode.

Both platforms share these properties:
- Elevations are counted at **start time** via `OnElevated`, not in the OnStop
  session path — a short-lived elevated installer must count even if it dies
  before `minLifetime`. A cancelled UAC prompt or `sudo` password rejection
  never creates a process, so it is never counted.
- Processes already elevated when the agent starts are adopted, not counted
  (`ScanExistingProcesses` doesn't run the check), so a restart never
  manufactures elevation events.
- Not persisted: like every other counter it restarts from 0 with the agent.

**Known limitation (Windows):** `OpenProcess` intermittently fails with
"The parameter is incorrect" for some short-lived or MSIX-packaged
processes (`msedge.exe`, `consent.exe`, `WindowsTerminal.exe` were all
observed on real hardware) — logged as `"could not read token for
elevation check"`, treated as unknown and simply not counted, same as any
other unreadable process. Root cause not yet identified (possibly a race
with process exit, possibly a packaged-app access restriction); harmless
in that it fails safe, but means an elevation of exactly one of these
processes could go uncounted. Not observed for ordinary unpackaged
executables (`cmd.exe`, `powershell.exe`).

### `internal/monitor/tracker.go`

Active process state management:
- Maintains map of running processes
- Handles checkpointing for metrics aggregation
- Deduplicates by (app, user, hostname) to prevent double-counting
- **User Filtering**: Only records metrics for valid human users (excludes system/computer accounts) — see `internal/userid/`
- Integrates with foreground poller

### `internal/logon/`

OS logon session tracking — the source of truth for the four `user_session_*`
metrics:

- `Enumerator` is platform-specific: `WTSEnumerateSessions` on Windows (console,
  RDP, and disconnected sessions — Fast User Switching included, since Windows
  keeps a distinct WTS session ID per switched-in user and only flips its
  connect-state on switch, never tearing the session down). `enum_other.go` is
  a no-op stub so the package builds and its tests run on any OS.
- macOS enumeration (`enum_darwin.go`) has two disjoint sources: one session
  per running `loginwindow` process (one per Fast-User-Switched-in GUI user —
  macOS keeps every FUS'd-in user's session alive simultaneously, each with
  its own `loginwindow` instance, which is the only signal that still sees a
  user switched into the background) plus `utmpx` records for anything other
  than the console line (SSH — `loginwindow` has no equivalent for a remote
  shell). `utmpx`'s own console line is deliberately skipped: it is
  effectively single-console and in practice only ever reflects whichever
  user is currently frontmost, so it can't represent FUS on its own.
- `Tracker` diffs each poll against the last and drives the metrics. It counts a
  logon only after the first poll has seeded state: sessions already open when
  the agent starts are **adopted**, not counted. `LoginTime` comes from the OS, so
  session duration survives an agent restart.
- Time accrues once per canonical user even when they hold several OS sessions
  (console + SSH is one occupant).
- `Tracker` never trusts an OS-reported `LoginTime` further back than
  `maxPlausibleSessionAge` (400 days) — found via two real, unrelated OS bugs:
  a Mac with a dying RTC/CMOS battery wrote a `utmpx` record under the wrong
  wall-clock year, and `loginwindow` — which launches before the clock syncs
  to NTP/RTC at boot — permanently freezes its libproc-reported start time to
  that pre-sync reading for its entire lifetime, even after the kernel's own
  boot-time estimate is later corrected (observed on real hardware as a
  literal start time of 1976). Either failure mode would otherwise inflate
  `user_session_duration_seconds` by months or years; an implausible value is
  substituted with "now" instead, same as the existing zero/future-time guard.

This replaced a refcount proxy that inferred a logon from the first tracked
process and a logoff from the last one exiting. On machines that are never signed
out — kiosk accounts, service accounts — the refcount never returned to zero, so
exactly one logon was ever recorded and every report built on
`increase(user_session_logins_total[...])` came back empty.

### `internal/userid/`

Username resolution, applied before any username reaches a metric label:
- `Canonicalize` strips a `DOMAIN\` prefix and an `@domain` suffix and lowercases,
  so a Windows domain account (`COLGATE\jdoe`) and its macOS counterpart (`jdoe`)
  share one time series.
- `Policy.Resolve` returns the canonical username and whether the account is
  ignored. Built-in defaults cover OS and service accounts; the server pushes
  additional ignore patterns and aliases on top.
- `Holder` guards the active policy — the server replaces it on every heartbeat
  while process events resolve usernames concurrently.

The same rules exist in `server/internal/userid/` so that what the agent drops at
collection time and what reports filter at query time agree. Keep them in sync.

In `cmd/agent/helpers.go`, `resolveUser` is the only function collection code
should call: it returns the canonical name to label with, or false to skip.
`isValidUser` applies the built-in rules only; it has no production callers
and is kept for tests.

`Policy.Resolve` precedence (identical to the server copy):
  1. Built-in checks (structural, default ignore list): ignored. An alias cannot rescue these.
  2. Admin ignore rules: ignored. An admin ignore beats any alias.
  3. Aliases, most specific first (exact before wildcard, then longer pattern, then lexical): tracked under the alias's canonical.
  4. Otherwise tracked under its canonical form.

### Foreground time, idle detection and the session helper

`internal/session/` (samples, hub, supervisor, helper) and
`internal/monitor/foreground_poller.go` (crediting).

**Why a helper.** The Windows service runs in session 0, whose
`GetForegroundWindow` cannot see a user's desktop; a macOS root LaunchDaemon is
outside the console user's GUI session, so `CGWindowListCopyWindowInfo` badly
undercounts. Neither can read input idle time either. So the service launches a
copy of its own binary as `openlabstats-agent session-helper [--uid N]` inside
each user session. Every 5s the helper writes one JSON line to stdout,
`{"pid":<foreground pid>,"idleMs":<ms since last input>}`, and exits when a
write fails. It never reads `agent.yaml` or opens the agent log.

- **Windows**: foreground via `GetForegroundWindow`; idle via `GetLastInputInfo`
  vs `GetTickCount` (uint32 subtraction, so tick wraparound is safe). The
  supervisor reconciles every 30s: each `WTSActive` session with a user gets a
  helper started via `WTSQueryUserToken` + `CreateProcessAsUser` on
  `winsta0\default`. stdout is an anonymous pipe inherited only by that child
  (`PROC_THREAD_ATTRIBUTE_HANDLE_LIST`), so the pipe's identity is the session
  it was launched into. Helpers are assigned to a kill-on-close job object,
  so they die with the service and never lock the exe during an MSI upgrade.
  A sample's PID must belong to the helper's session (`ProcessIdToSessionId`).
- **macOS**: only the console user (`/dev/console` owner; uid 0 = login
  window = none). Spawned as `launchctl asuser <uid> <exe> session-helper --uid
  <uid>`, then the helper drops root to that user (WindowServer rejects other
  uids). Idle via IOKit `IOHIDSystem` `HIDIdleTime`. A sample's PID must be
  owned by the helper's uid.
- **Restarts**: at most one spawn per session per 30s; 5 consecutive exits
  within 10s back off to 10 minutes (one Warn). If the agent lacks privilege
  (console/test mode) it logs one Warn and stops trying.
- **Fallback**: when no helper has delivered a sample in the last 15s the poller
  uses the old in-process lookup, with no idle information.

**Crediting.** Each 1s tick, every fresh sample (one per session, so several RDP
sessions each credit their own foreground app) is credited the elapsed time,
unless its idle time is at or above the threshold, in which case the time goes
to `openlabstats_foreground_idle_seconds_total` instead. A tick gap over 4x the
interval (sleep/suspend) credits nothing.

**Idle threshold.** `monitor.idleThreshold` (default 15m); the server's
`idleThresholdSeconds` in the registration settings overrides it (absent =
keep config, 0 = disabled).

### `internal/normalizer/`

Software name resolution:
- `mapping.go` - Reads `software-map.json`, provides lookup by exe name
- `normalizer.go` - Combines mapping + PE metadata
- `pe.go` - Reads PE version info (FileDescription, CompanyName)

### `internal/inventory/registry.go`

Installed software scanning:
- Reads `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
- Also `HKLM\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`
- Populates `openlabstats_installed_software_info` gauge

### `internal/enrollment/client.go`

Server communication:
- `Register()` - POST to `/api/v1/agents/register`
- `RunHeartbeat()` - Periodic registration (default 2 min)
- Sends: hostname, IP, OS version, agent version, port
- Receives: fleet settings, update URL, ignored exe names, and the **user policy**
  (`stripDomain`, `ignorePatterns`, `aliases`), which is applied via the handler
  registered with `WithUserPolicyHandler`
- `FetchUserPolicy()` - GET `/api/v1/users/policy`, called once at startup so
  already-running processes are attributed correctly before the first heartbeat

### No local persistence

Counters are not restored at startup. Prometheus treats a counter that restarts
from 0 as a normal reset; restoring a lower persisted total made it look like a
reset and counted the whole restored value as new usage.

Because `increase()`/`rate()` cannot count the first sample of a series that
first appears already non-zero, every counter (`metrics.BaselineCounterVec`) is
exposed at a **zero baseline**: a new label set is created at 0 and its first
amount is held back until something downstream has seen that 0. Two release modes:

- **Push mode (production, a `server.reportURL` is set):** Prometheus does not
  scrape agents; the agent POSTs its snapshot every 30s, the server keeps only the
  latest per agent, and Prometheus scrapes that store every 30s. So local `/metrics`
  reads release nothing. `Metrics.BeginDelivery` runs before `PushMetrics` gathers
  its body and `Metrics.Delivered` after a 2xx POST (wired via
  `Client.WithMetricsDeliveryHooks`). A pending label set records its first
  delivery whose body contained the zero and is released on a later successful
  delivery once that zero has been in place >= 75s (`DefaultPushHold`, 2.5x the
  scrape interval, since the next push can overwrite the zero before a scrape).
- **Local-scrape mode (no server URL):** `Metrics.ScrapeHandler` releases after
  each scrape for label sets created before it started.

No timer fires on its own: release is evaluated only on deliveries/scrapes, so an
outage never releases anything. Tests call `Metrics.ReleasePending()` instead of scraping.

The agent's own executable (which includes the `session-helper` process, run as
the signed-in user) is excluded from process tracking in code
(`monitor/selfexclude.go`), on both the live path and the startup scan.

## Configuration (`configs/agent.yaml`)

```yaml
server:
  port: 9183              # Prometheus metrics port
  metricsPath: /metrics
  reportURL: ""           # Central server URL for enrollment

monitor:
  reconcileInterval: 30s  # Checkpoint interval
  minLifetime: 2s         # Ignore processes shorter than this
  idleThreshold: 15m      # No input for this long = foreground time not credited (server can override; 0 from server disables)
  excludePatterns:        # Regex patterns to skip

normalizer:
  mappingFile: configs/software-map.json
  mappingUpdateURL: ""    # Server endpoint for mapping updates
  mappingRefreshInterval: 1h

inventory:
  scanInterval: 1h

logging:
  level: info
  filePath: logs/agent.log
  maxSizeMB: 50   # rotate once the log exceeds this size (default 50)
  maxBackups: 3   # rotated generations kept: path.1 (newest) .. path.N (default 3)
```

**Log rotation.** `agent/internal/logrotate` wraps the log file so it can't
grow without bound over a long agent uptime — append-only logging with no cap
is how `agent.log` reached 100+ GB on some lab Macs (v0.5.4 and earlier): a
per-tick debug line in `proc_darwin.go`'s `currentSnapshot` fired for every
already-seen root-owned process on every one-second poll, forever, compounded
by the shipped configs defaulting to `level: debug` instead of the documented
`info`. Both are fixed (the darwin per-pid log is now gated on `isNewRoot`,
the "snapshot pass complete" summary only logs on change, and the shipped
configs default to `info`), but rotation exists as a backstop regardless of
level or future logging additions. If an existing log file is already over
`maxSizeMB` when the agent starts, it's truncated in place rather than
preserved as a `.1` backup — a file that large at startup is leftover runaway
growth, not a normal rotation boundary, and keeping it as a multi-gigabyte
backup would just relocate the disk problem instead of fixing it.

**macOS also had a second, unrotated copy of the same spam.** The launchd
plist's `StandardOutPath` captured the process's raw stdout to
`/var/log/openlabstats/agent-stdout.log` — and since `setupLogger` also wrote
every log line to `os.Stdout`, that file silently duplicated everything
landing in `agent.log`, with no cap of its own. Fixed two ways:
`setupLogger` now only echoes to stdout when it's a real terminal (checked
via `os.ModeCharDevice`), so a launchd-run agent — which has no one watching
stdout — no longer writes there at all; and `internal/service/darwin.go`'s
`Run()` calls `logrotate.TruncateIfOversized` on both
`agent-stdout.log`/`agent-stderr.log` at every start, so an already-bloated
copy from an older agent version self-heals on the next restart instead of
needing manual cleanup on each machine.

## Building

```powershell
cd agent
go build -o openlabstats-agent.exe ./cmd/agent/
```

## Running

```powershell
# Console mode (for testing)
.\openlabstats-agent.exe --config configs\agent.yaml

# Install as Windows service
.\openlabstats-agent.exe install
net start OpenLabStats

# Uninstall
net stop OpenLabStats
.\openlabstats-agent.exe uninstall
```

## CLI Tools

The agent provides several CLI commands for querying status and configuration:

These are bare subcommands, not flags — `main.go` matches `os.Args[1]` literally, so a
dash-prefixed form like `--status` is not recognized and instead starts the agent in
console mode.

| Command | Description |
|---------|-------------|
| `version` | Print agent version |
| `serveraddress` | Print configured server URL (after registry overrides) |
| `building` | Print configured building |
| `room` | Print configured room |
| `heartbeat` | Print heartbeat interval (from server settings) |
| `maintenancewindow` | Print maintenance window status and configured times |
| `setmaintenance <val>` | Set maintenance override (`true`, `false`, or `auto`) |
| `status` | Print full agent status (version, building, room, server, heartbeat, maintenance) |

`setmaintenance` persists to a `maintenance_override` marker file in the install
root (`internal/enrollment/maintenance_override.go`) rather than in-process state —
each CLI invocation is its own process, so an in-process variable would never
survive past that one command, and the running agent service (a separate, already-
running process) needs to see it too. `Client.inMaintenanceWindow`, consulted by
`RunHeartbeat` before every self-update, reads this same file and lets it override
the server's time-based window outright in either direction.

### Examples

```powershell
# Check agent version
.\openlabstats-agent.exe version

# Check server address
.\openlabstats-agent.exe serveraddress

# Check full status
.\openlabstats-agent.exe status

# Check maintenance window status
.\openlabstats-agent.exe maintenancewindow

# Force maintenance mode (useful before updates)
.\openlabstats-agent.exe setmaintenance true
```

### Offline Behavior

Commands that require server connection (`--heartbeat`, `--maintenancewindow`, `--status`) will show "unknown" or cached values if the server is unreachable. Config-based commands (`--version`, `--serveraddress`, `--building`, `--room`) work offline.

## MSI Installer

The agent can be deployed via MSI with full support for silent installation and remote configuration.

### Public Properties

| Property | Description | Default |
|----------|-------------|---------|
| `SERVERADDRESS` | URL of the central management server — **must include the scheme** | `""` |
| `PORT` | Prometheus metrics scrape port | `9183` |
| `BUILDING` | Lab building name for auto-assignment | `""` |
| `ROOM` | Lab room number for auto-assignment | `""` |
| `MAPPINGUPDATEURL` | Override the mapping URL (derived from `SERVERADDRESS` by default) | `""` |
| `INSTALLDIR` | Custom installation path | `C:\Program Files\OpenLabStats` |

### Silent Install Examples

```powershell
# Standard install with server enrollment
msiexec /i openlabstats-agent.msi /qn SERVERADDRESS="https://openlabstats.campus.edu"

# Install with automatic lab and room assignment
msiexec /i openlabstats-agent.msi /qn SERVERADDRESS="https://server.campus.edu" BUILDING="Science Hall" ROOM="302"
```

### How Configuration Is Applied

The MSI records its properties under `HKLM\SOFTWARE\OpenLabStats` using native WiX
`RegistryValue` elements. At startup the agent reads that key and layers the values over
`agent.yaml` (`internal/config/override_windows.go`); a non-empty registry value wins,
and a missing key is normal for hand-configured installs.

| Registry value | From property |
|---|---|
| `ServerAddress` | `SERVERADDRESS` |
| `MappingUpdateURL` | `MAPPINGUPDATEURL`, else `SERVERADDRESS` + `/api/v1/mappings/agent` |
| `Port` | `PORT` |
| `Building` | `BUILDING` |
| `Room` | `ROOM` |
| `InstalledVersion` | `ProductVersion` (recorded for support) |

This replaced a deferred PowerShell custom action that regex-patched `agent.yaml` with
`Return="ignore"`. Because failures were ignored, a blocked or failing PowerShell left
`reportURL` empty while msiexec still reported success — the agent installed, the service
started, and it silently never registered. Registry writes are transactional and roll back.

### Fleet Deployment (SCCM / Intune / GPO)

> **`SERVERADDRESS` must include the scheme.** A bare hostname is the one mistake that
> reliably produces a fleet of agents that install successfully and never register: every
> request fails with `unsupported protocol scheme ""`, and the failure is only visible in
> the agent's own log. An Academic SCCM rollout was lost to exactly this.

```powershell
msiexec /i "openlabstats-agent-<version>.msi" /qn REBOOT=ReallySuppress ^
    SERVERADDRESS="https://openstats.colgate.edu" ^
    BUILDING="Case Library" ROOM="204" ^
    /l*v C:\Windows\Temp\openlabstats-install.log
```

Recent agents normalize a scheme-less address as a safety net, but do not rely on it —
older agents already in the field cannot.

**Verify a pilot machine before rolling out to a collection:**

```powershell
# 1. The installer recorded what you passed
reg query "HKLM\SOFTWARE\OpenLabStats"

# 2. The agent resolved it (should print an absolute URL)
& "C:\Program Files\OpenLabStats\openlabstats-agent.exe" serveraddress

# 3. The server saw it — the host should appear with a fresh lastSeen
curl "https://openstats.colgate.edu/api/v1/agents"
```

A successful `msiexec` exit code alone is **not** evidence of enrollment. Confirm the
machine appears in the portal before scaling out.

### Auto-Registration Logic

When an agent registers with the server:
1. It sends the `BUILDING` and `ROOM` configured during installation.
2. The server looks for a lab matching that building and room.
3. If a match is found, the agent is automatically assigned to that lab.
4. If no match is found, the server **automatically creates a new lab** and assigns the agent to it.
```

## Metrics Endpoint

- **Metrics**: `http://localhost:9183/metrics`
- **Health**: `http://localhost:9183/health`

## Dependencies

- Go 1.21+
- Windows 10/11
- Prometheus (for collection)
- Optional: Central server (for fleet management)

## Common Tasks

### Adding a New Metric

1. Add to `internal/metrics/prometheus.go`
2. Wire up collection in `cmd/agent/main.go`
3. Update Grafana dashboards
4. Document in README.md

### Changing how sessions are counted

1. `internal/logon/tracker.go` — diff/metric logic, covered by tests that run on
   any platform
2. `internal/logon/enum_windows.go` / `enum_darwin.go` — platform enumeration;
   these need a real Windows or macOS host to validate, not just a cross-compile
3. Session metrics have exactly one writer. Nothing outside this package may
   touch `UserSession*`, or a session gets counted twice.

### Changing user filtering or correlation

1. `internal/userid/` — resolution rules (mirror the change in `server/internal/userid/`)
2. `cmd/agent/helpers.go` — `resolveUser` is the single entry point for collection code
3. Ignore lists and aliases are **server-managed** — add them in the web portal
   under **Users**, not in agent code

### Adding Exclude Pattern

Add regex to `monitor.excludePatterns` in `configs/agent.yaml`

### Modifying Software Mapping

Edit `configs/software-map.json` or manage via server UI
