# Server Component Documentation

The OpenLabStats server is a Go HTTP service that manages agent enrollment, software mappings, lab groupings, and reporting. It also generates Prometheus target files for automatic service discovery.

## Overview

The server:
1. Provides REST API for agent registration and fleet management
2. Stores data in PostgreSQL
3. Writes Prometheus file_sd targets for agent discovery
4. Serves the React frontend (SPA)
5. Generates customized agent installers

## Key Packages

### `internal/api/router.go`

Main HTTP router using chi:
- CORS is off by default (same-origin SPA); `cors.allowedOrigins` opts origins in. Cross-site POST/PUT/PATCH/DELETE (Sec-Fetch-Site / Origin) are rejected with 403; requests with neither header (agents, curl, openstatsctl) pass
- Registers all API routes
- Serves Swagger UI at `/api/docs`
- Serves frontend SPA at `/*`

### API Endpoints

| Route | Method | Description |
|-------|--------|-------------|
| `/api/v1/agents/register` | POST | Agent registration/heartbeat |
| `/api/v1/agents` | GET | List all agents |
| `/api/v1/agents/{id}` | GET | Get agent details |
| `/api/v1/agents/{id}/lab` | PUT | Assign agent to lab |
| `/api/v1/agents/{id}` | DELETE | Remove agent |
| `/api/v1/labs` | GET, POST | List/create labs |
| `/api/v1/labs/{id}` | GET, PUT, DELETE | Lab CRUD |
| `/api/v1/mappings` | GET, POST | List/create mappings |
| `/api/v1/mappings/agent` | GET | Agent-facing mapping JSON |
| `/api/v1/mappings` | PUT | Bulk update mappings |
| `/api/v1/users` | GET | Users seen in metrics, grouped by canonical identity |
| `/api/v1/users/policy` | GET, PUT | User policy (domain stripping); GET is also the agent-facing endpoint |
| `/api/v1/users/ignore` | POST | Ignore a username (quick action) |
| `/api/v1/users/mappings` | GET, POST, PUT | User ignore/correlation rules |
| `/api/v1/users/mappings/{id}` | DELETE | Delete a user rule |
| `/api/v1/users/mappings/{id}/ignore` | PATCH | Toggle a rule's ignored flag |
| `/api/v1/reports/top-apps` | GET | Top applications by usage |
| `/api/v1/reports/usage-by-lab` | GET | Foreground (active) seconds grouped by lab + app |
| `/api/v1/reports/active-users` | GET | Currently active users |
| `/api/v1/reports/summary` | GET | Overview statistics |
| `/api/v1/reports/top-apps-by-elevations` | GET | Top apps by privilege-elevation launch count (UAC on Windows, sudo/admin authorization on macOS) |
| `/api/v1/reports/top-users-by-elevations` | GET | Top users by privilege-elevation launch count |
| `/api/v1/installers/generate` | POST | Generate custom installer |
| `/api/v1/settings` | GET | System settings |
| `/health` | GET | Health check |

Fleet settings (`PUT /api/v1/settings`, returned to agents in the register response's `settings`) include
`idleThresholdSeconds` (default 900): seconds without keyboard/mouse input before an agent stops counting
foreground time. `0` disables; otherwise 60..86400 (else 400). The PUT body is decoded onto the stored
settings, so an omitted field keeps its stored value (an old client can't silently reset it to 0).

### `internal/store/postgres.go`

PostgreSQL connection and migrations:
- Connects via pgxpool
- Auto-runs migrations on startup

**Tables:**
- `labs` - Lab/room definitions
- `agents` - Registered agents with status, lab assignment
- `software_mappings` - Software name normalization rules
- `user_mappings` - User ignore rules and cross-platform identity correlation
- `installer_builds` - Generated installer records

### `internal/discovery/file_sd.go`

Prometheus file-based service discovery:
- `Refresh()` - Queries agents from DB, writes JSON to configured path
- Format: file_sd compatible JSON with `targets`, `labels`
- Includes: `__address__`, `lab`, `building`, `room`, `hostname`, `agent_version`
- **Trigger**: Automatic refresh when labs or agent assignments change

### `internal/api/agents.go`

Agent registration handler:
- Validates hostname
- Upserts agent to DB
- Triggers target refresh on change
- Handles heartbeat (re-registration)
- Decides each heartbeat's `updateUrl`: a manual force-update (one-shot, via
  `SetAgentPendingUpdate`) always wins and bypasses the throttle; otherwise the
  staggered rollout controller decides (see `rollout.go`).
- Whenever `updateUrl` is non-empty, also computes `updateChecksum` (SHA-256 of
  that file, via `installerChecksumForURL` in `installers.go`, cached by
  mtime/size) so the agent can verify the download before executing it.

### `internal/api/rollout.go`

Staggered auto-update rollout controller. When `auto_update_enabled` is on, the
server rolls agents forward to the newest installer for their platform (macOS
`.pkg` / Windows `.msi` tracked independently, or a pinned `target_agent_version`),
a bounded number at a time (`rollout_max_concurrent`), only inside the
maintenance window (enforced server-side here, mirroring the agent's window
check). A "slot" is claimed via `store.ClaimUpdateSlot` (exact cap via a Postgres
advisory lock) and held until the agent reports a version >= target
(`ReleaseUpdateSlot`) or `rollout_grace_seconds` lapses. While in flight the
server sends `""` rather than re-offering, so guard-less older agents don't stack
installers. An agent is offered the same target at most `maxRolloutAttempts` (3)
times (`agents.update_attempts`); after that it is reported as `failed` (with
`failedHosts`) and no longer holds a slot, so a machine that can never install
can't starve the rest of the rollout. A new target or reaching the target
resets the count; a portal Force Update bypasses the cap. `GET /agents/rollout-status` reports
per-platform progress. Nothing
here fires while `auto_update_enabled` is false — the fleet is frozen by default.

### `internal/installersync/`

Background poller (started from `cmd/server/main.go` when
`installerSync.enabled`, default on) that fetches new `.pkg`/`.msi` assets from
the latest GitHub release into `<publicDir>/installers/`, so a published release
becomes available to the rollout with no manual fetch step. It only adds files
(never deletes) and writes from inside the container (correct SELinux label). It
is independent of the rollout switch — it stocks installers; `auto_update_enabled`
controls whether agents actually move.

### `internal/userid/`

User identity resolution, shared in spirit with `agent/internal/userid` (the two
copies are deliberate — agent and server are separate Go modules; keep
`Canonicalize` and `MatchGlob` in sync):

- `Canonicalize` strips a `DOMAIN\` prefix and an `@domain` suffix and lowercases,
  so `COLGATE\JDoe`, `jdoe@colgate.edu`, and `jdoe` resolve to one identity.
- `Policy.Resolve` returns the canonical username and whether the account is
  ignored, in this order (identical in the agent copy; rule slice order does not matter):
  1. Built-in checks (structural, default ignore list): ignored. An alias cannot rescue these.
  2. Admin ignore rules: ignored. An admin ignore beats any alias.
  3. Aliases, most specific first (exact before wildcard, then longer pattern, then lexical): tracked under the alias's canonical.
  4. Otherwise tracked under its canonical form.
- `Policy.IgnoreMatcher` renders the ignore set as a PromQL `user!~` matcher.
  This is required for app-level reports, which aggregate the user label away and
  therefore cannot filter ignored accounts after the fact. Patterns with
  characters that cannot appear in a username are dropped, not escaped.

### `internal/api/users.go`

Users page and agent-facing policy: discovered-user listing (Prometheus `user`
label values grouped by canonical identity), rule CRUD, and the policy payload
that rides along with every agent heartbeat.

### `internal/api/reports.go`

Report generation:
- Queries PostgreSQL for aggregated data
- Supports time range filtering (`?range=24h`)
- Returns JSON summaries

### `internal/api/installers.go`

Installer generation:
- Accepts server address, port, version
- Generates customized agent config
- (See server/web/web.md for frontend integration)

### `cmd/openstatsctl/`

CLI client for a live instance, used directly and through the `openstats` skill.
Stdlib only, and payload types are declared locally rather than imported from
`internal/store`, so the binary carries no Postgres driver and does not track the
DB schema.

- `client.go` — HTTP plumbing, API payload types, error shaping
- `render.go` — table output and Prometheus instant-vector rendering
- `main.go` — subcommand dispatch, flag helpers, usage

Reads cover agents, labs, users, rules, policy, mappings, reports, and settings.
Writes are curated: ignore/unignore/alias users, delete a user rule, set or
ignore a software mapping, assign an agent to a lab. Deleting agents, forcing
updates, and writing settings are intentionally absent.

## Configuration (`config/server.yaml`)

```yaml
server:
  port: 8080
  host: ""

database:
  host: postgres
  port: 5432
  user: openlabstats
  password: openlabstats
  dbName: openlabstats
  sslMode: disable

prometheus:
  url: http://prometheus:9090

fileSD:
  outputPath: /etc/prometheus/file_sd/openlabstats.json
```

## Building

```powershell
cd server
go build -o server.exe ./cmd/server/
```

## Running

```powershell
# With config
.\server.exe config\server.yaml

# Via Docker (local dev only)
cd server
docker-compose up -d
```

Production runs on **podman02** and is deployed by the GitHub Action in the private
`rcobb2/OpenStats-deploy` repo (image tag bump pushed to `main`) — not by running compose
on the host. See the Deployment section in
`CLAUDE.md`/`AGENTS.md`.

## Database Schema

```sql
labs:
  id, name, building, room, description, created_at, updated_at
  (Supports inline editing and resizable UI columns)

agents:
  id (PK), hostname, ip_address, os_version, agent_version,
  lab_id (FK), port, status, last_seen, created_at, updated_at

software_mappings:
  id, exe_name (UNIQUE), display_name, category, publisher,
  family, source, created_at, updated_at

user_mappings:
  id, pattern (UNIQUE, lowercased), canonical_user, display_name,
  notes, source, ignored, created_at, updated_at
  (ignored=true drops the account entirely; canonical_user merges it
   into another identity. Patterns support "*" wildcards.)

installer_builds:
  id, server_address, port, version, filename, created_at
```

## Common Tasks

### Adding a New API Endpoint

1. Add route in `router.go`
2. Create handler in `internal/api/<entity>.go`
3. Add DB operations in `store/postgres.go`
4. Add Swagger annotations (or run `swag init`)
5. Add client function in `web/src/api.js`
6. Add frontend component if needed

### Modifying Agent Registration

- Handler: `internal/api/agents.go:RegisterAgent`
- Agent client: `agent/internal/enrollment/client.go`
- DB: `store/postgres.go` (UpsertAgent)
- Prometheus: `discovery/file_sd.go`

### Changing user filtering or correlation

1. `server/internal/userid/` — resolution rules (mirror in `agent/internal/userid/`)
2. `server/internal/store/postgres.go` — `user_mappings` operations
3. `server/internal/api/users.go` — handlers and the agent policy payload
4. `server/internal/api/reports.go` — user-keyed reports merge by canonical name
   in Go rather than using PromQL `topk`, because ranking has to happen after the
   merge

### Adding a Report

1. Add DB query in `store/postgres.go`
2. Add handler in `api/reports.go`
3. Add route in `router.go`
4. Add API function in frontend
5. Add UI component

## Dependencies

- Go 1.21+
- PostgreSQL
- Docker (for full stack)
- Node.js 18+ (for frontend dev)

## Ports

- `8080` - Server HTTP (API + frontend)
- `5432` - PostgreSQL (via Docker)
- `9090` - Prometheus (via Docker)
- `3000` - Grafana (via Docker)
