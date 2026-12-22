package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store wraps a PostgreSQL connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// New creates a new store and runs migrations.
func New(ctx context.Context, dsn string) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("ping database: %w", err)
	}

	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Close shuts down the connection pool.
func (s *Store) Close() {
	s.pool.Close()
}

// migrate creates the database schema.
func (s *Store) migrate(ctx context.Context) error {
	schema := `
	CREATE TABLE IF NOT EXISTS labs (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL,
		building    TEXT NOT NULL DEFAULT '',
		room        TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS agents (
		id          TEXT PRIMARY KEY,
		hostname    TEXT NOT NULL,
		ip_address  TEXT NOT NULL DEFAULT '',
		os_version  TEXT NOT NULL DEFAULT '',
		agent_version TEXT NOT NULL DEFAULT '',
		lab_id      TEXT REFERENCES labs(id) ON DELETE SET NULL,
		port        INT NOT NULL DEFAULT 9183,
		status      TEXT NOT NULL DEFAULT 'unknown',
		pending_update TEXT NOT NULL DEFAULT '',
		last_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS software_mappings (
		id           SERIAL PRIMARY KEY,
		exe_name     TEXT NOT NULL UNIQUE,
		display_name TEXT NOT NULL,
		category     TEXT NOT NULL DEFAULT 'Unknown',
		publisher    TEXT NOT NULL DEFAULT '',
		family       TEXT NOT NULL DEFAULT '',
		source       TEXT NOT NULL DEFAULT 'manual',
		ignored      BOOLEAN NOT NULL DEFAULT FALSE,
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS user_mappings (
		id             SERIAL PRIMARY KEY,
		pattern        TEXT NOT NULL UNIQUE,
		canonical_user TEXT NOT NULL DEFAULT '',
		display_name   TEXT NOT NULL DEFAULT '',
		notes          TEXT NOT NULL DEFAULT '',
		source         TEXT NOT NULL DEFAULT 'manual',
		ignored        BOOLEAN NOT NULL DEFAULT FALSE,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE TABLE IF NOT EXISTS installer_builds (
		id             SERIAL PRIMARY KEY,
		server_address TEXT NOT NULL,
		port           INT NOT NULL DEFAULT 9183,
		version        TEXT NOT NULL,
		filename       TEXT NOT NULL,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	CREATE INDEX IF NOT EXISTS idx_agents_lab ON agents(lab_id);
	CREATE INDEX IF NOT EXISTS idx_agents_status ON agents(status);
	CREATE INDEX IF NOT EXISTS idx_agents_last_seen ON agents(last_seen);
	CREATE INDEX IF NOT EXISTS idx_mappings_exe ON software_mappings(exe_name);
	CREATE INDEX IF NOT EXISTS idx_user_mappings_pattern ON user_mappings(pattern);
	CREATE INDEX IF NOT EXISTS idx_user_mappings_canonical ON user_mappings(canonical_user);

	ALTER TABLE labs ADD COLUMN IF NOT EXISTS room TEXT NOT NULL DEFAULT '';

	CREATE TABLE IF NOT EXISTS settings (
		key         TEXT PRIMARY KEY,
		value       TEXT NOT NULL,
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);

	-- Initialize default settings if they don't exist
	INSERT INTO settings (key, value) VALUES ('heartbeat_interval_seconds', '120') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('update_interval_seconds', '3600') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('stale_timeout_days', '90') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('idle_threshold_seconds', '900') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('min_agent_version', '0.1.7') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('maintenance_window_start', '') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('maintenance_window_end', '') ON CONFLICT DO NOTHING;

	-- Staggered auto-update rollout controls (see server/internal/api RegisterAgent).
	INSERT INTO settings (key, value) VALUES ('auto_update_enabled', 'false') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('rollout_max_concurrent', '20') ON CONFLICT DO NOTHING;
	INSERT INTO settings (key, value) VALUES ('rollout_grace_seconds', '900') ON CONFLICT DO NOTHING;
	-- Grace < 60 used to be accepted (0 disabled the concurrency cap) and is now
	-- rejected on save; reset stored values so the Settings page, which has no
	-- grace input and resubmits what it loaded, can still save.
	UPDATE settings SET value = '900' WHERE key = 'rollout_grace_seconds' AND CASE WHEN value ~ '^[0-9]{1,9}$' THEN value::int < 60 ELSE true END;
	INSERT INTO settings (key, value) VALUES ('target_agent_version', '') ON CONFLICT DO NOTHING;

	-- Migration: add pending_update column if it doesn't exist
	ALTER TABLE agents ADD COLUMN IF NOT EXISTS pending_update TEXT NOT NULL DEFAULT '';

	-- Migration: staggered-rollout bookkeeping. update_offered_at is when the
	-- server last handed this agent a version-based update URL (NULL = not in
	-- flight); update_target_version is the version it was offered toward. A slot
	-- is held from offer until the agent reports >= target or the grace window
	-- lapses (see ClaimUpdateSlot / ReleaseUpdateSlot).
	ALTER TABLE agents ADD COLUMN IF NOT EXISTS update_offered_at TIMESTAMPTZ;
	ALTER TABLE agents ADD COLUMN IF NOT EXISTS update_target_version TEXT NOT NULL DEFAULT '';
	CREATE INDEX IF NOT EXISTS idx_agents_update_offered ON agents(update_offered_at);
	-- Migration: how many times the agent has been offered update_target_version
	-- without reaching it. Capped by ClaimUpdateSlot so an agent that can never
	-- install stops holding a rollout slot every grace period.
	ALTER TABLE agents ADD COLUMN IF NOT EXISTS update_attempts INT NOT NULL DEFAULT 0;

	-- Migration: add ignored column to software_mappings if it doesn't exist
	ALTER TABLE software_mappings ADD COLUMN IF NOT EXISTS ignored BOOLEAN NOT NULL DEFAULT FALSE;
	`
	_, err := s.pool.Exec(ctx, schema)
	if err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// --- Agent operations ---

type Agent struct {
	ID            string  `json:"id"`
	Hostname      string  `json:"hostname"`
	IPAddress     string  `json:"ipAddress"`
	OSVersion     string  `json:"osVersion"`
	AgentVersion  string  `json:"agentVersion"`
	LabID         *string `json:"labId,omitempty"`
	Port          int     `json:"port"`
	Status        string  `json:"status"`
	PendingUpdate string  `json:"pendingUpdate,omitempty"`
	Building      string  `json:"building"`
	Room          string  `json:"room"`
	// Staggered-rollout state. UpdateOfferedAt is nil when the agent is not
	// currently in flight for an auto-update; UpdateTargetVersion is the version
	// it was last offered toward.
	UpdateOfferedAt     *time.Time `json:"updateOfferedAt,omitempty"`
	UpdateTargetVersion string     `json:"updateTargetVersion,omitempty"`
	// UpdateAttempts is how many times it has been offered UpdateTargetVersion.
	UpdateAttempts int       `json:"updateAttempts,omitempty"`
	LastSeen       time.Time `json:"lastSeen"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// UpsertAgent registers or updates an agent (idempotent on hostname).
func (s *Store) UpsertAgent(ctx context.Context, a *Agent) error {
	// lab_id is sticky after its first assignment (see the UPSERT's COALESCE
	// below, which never overwrites an existing value) — so only resolve or
	// auto-create a lab when this agent doesn't already have one. Previously
	// this ran on every single heartbeat regardless, which was pure waste for
	// an already-assigned agent and, worse, silently created a brand new
	// orphan lab row every time a later heartbeat's building/room didn't
	// exactly match an existing lab — even though that lab would never
	// actually be used, since the agent's lab_id doesn't change either way.
	var existingLabID *string
	err := s.pool.QueryRow(ctx, `SELECT lab_id FROM agents WHERE id = $1`, a.ID).Scan(&existingLabID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("failed to check existing lab assignment: %w", err)
	}

	if existingLabID != nil {
		a.LabID = existingLabID
	} else if a.Building != "" && a.Room != "" {
		var labID string
		err := s.pool.QueryRow(ctx, `SELECT id FROM labs WHERE building = $1 AND room = $2`, a.Building, a.Room).Scan(&labID)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Warn("lab lookup failed during agent upsert", "building", a.Building, "room", a.Room, "error", err)
			}
			// Create new lab if not found.
			labID = fmt.Sprintf("%s-%s", a.Building, a.Room)
			labName := fmt.Sprintf("%s %s", a.Building, a.Room)
			if err := s.CreateLab(ctx, &Lab{
				ID:       labID,
				Name:     labName,
				Building: a.Building,
				Room:     a.Room,
			}); err != nil {
				// The derived ID may belong to a lab whose building/room were
				// edited; joining it would silently misassign the agent. Fall
				// back to a building+room match (lost creation race), else
				// leave the lab unassigned.
				slog.Warn("failed to auto-create lab during agent upsert", "labID", labID, "error", err)
				if err := s.pool.QueryRow(ctx, `SELECT id FROM labs WHERE building = $1 AND room = $2`, a.Building, a.Room).Scan(&labID); err != nil {
					labID = ""
				}
			}
		}
		if labID != "" {
			a.LabID = &labID
		}
	}

	_, err = s.pool.Exec(ctx, `
		INSERT INTO agents (id, hostname, ip_address, os_version, agent_version, port, status, pending_update, last_seen, lab_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), $9)
		ON CONFLICT (id) DO UPDATE SET
			ip_address = EXCLUDED.ip_address,
			os_version = EXCLUDED.os_version,
			agent_version = EXCLUDED.agent_version,
			port = EXCLUDED.port,
			status = EXCLUDED.status,
			pending_update = COALESCE(NULLIF(EXCLUDED.pending_update, ''), agents.pending_update),
			last_seen = NOW(),
			updated_at = NOW(),
			lab_id = COALESCE(agents.lab_id, EXCLUDED.lab_id)`, // Don't overwrite existing lab assignment if already set manually
		a.ID, a.Hostname, a.IPAddress, a.OSVersion, a.AgentVersion, a.Port, a.Status, a.PendingUpdate, a.LabID,
	)
	return err
}

// ListAgents returns all enrolled agents.
func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, hostname, ip_address, os_version, agent_version, lab_id, port, status, pending_update, update_offered_at, update_target_version, update_attempts, last_seen, created_at, updated_at
		FROM agents ORDER BY hostname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var agents []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.Hostname, &a.IPAddress, &a.OSVersion, &a.AgentVersion, &a.LabID, &a.Port, &a.Status, &a.PendingUpdate, &a.UpdateOfferedAt, &a.UpdateTargetVersion, &a.UpdateAttempts, &a.LastSeen, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

// GetAgent returns a single agent by ID.
func (s *Store) GetAgent(ctx context.Context, id string) (*Agent, error) {
	a := &Agent{}
	err := s.pool.QueryRow(ctx, `
		SELECT id, hostname, ip_address, os_version, agent_version, lab_id, port, status, pending_update, update_offered_at, update_target_version, update_attempts, last_seen, created_at, updated_at
		FROM agents WHERE id = $1`, id).
		Scan(&a.ID, &a.Hostname, &a.IPAddress, &a.OSVersion, &a.AgentVersion, &a.LabID, &a.Port, &a.Status, &a.PendingUpdate, &a.UpdateOfferedAt, &a.UpdateTargetVersion, &a.UpdateAttempts, &a.LastSeen, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// AssignAgentToLab assigns an agent to a lab. Pass labID="" to unassign (sets lab_id to NULL).
func (s *Store) AssignAgentToLab(ctx context.Context, agentID, labID string) error {
	var labIDVal interface{}
	if labID != "" {
		labIDVal = labID
	}
	tag, err := s.pool.Exec(ctx, `UPDATE agents SET lab_id = $1, updated_at = NOW() WHERE id = $2`, labIDVal, agentID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// DeleteAgent removes an agent.
func (s *Store) DeleteAgent(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM agents WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// SetAgentStatus explicitly sets an agent's status field.
func (s *Store) SetAgentStatus(ctx context.Context, id, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agents SET status = $1, updated_at = NOW() WHERE id = $2`, status, id)
	return err
}

// SetAgentPendingUpdate sets the update URL an agent should download and install.
func (s *Store) SetAgentPendingUpdate(ctx context.Context, id, updateURL string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agents SET pending_update = $1, updated_at = NOW() WHERE id = $2`, updateURL, id)
	return err
}

// ClearAgentPendingUpdate clears any pending update for an agent.
func (s *Store) ClearAgentPendingUpdate(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agents SET pending_update = '', updated_at = NOW() WHERE id = $1`, id)
	return err
}

// TakeAgentPendingUpdate atomically clears and returns any pending update URL in
// a single SQL statement, preventing the TOCTOU race where two concurrent
// heartbeats both read a non-empty value before either clears it.
// Returns "" with nil error when no update is pending.
func (s *Store) TakeAgentPendingUpdate(ctx context.Context, id string) (string, error) {
	var url string
	err := s.pool.QueryRow(ctx,
		`UPDATE agents SET pending_update = '', updated_at = NOW()
		 WHERE id = $1 AND pending_update != ''
		 RETURNING pending_update`,
		id,
	).Scan(&url)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return url, err
}

// ClaimUpdateSlot decides whether to hand agentID a staggered auto-update this
// heartbeat, enforcing a global in-flight budget. It returns true only when the
// agent should receive the update URL now.
//
//   - renew: the agent was already offered this same target within the grace
//     window — return false (send ""), leaving the slot held and the timestamp
//     untouched. Re-sending would make old, guard-less agents restack installers.
//
//   - claim: not currently in flight (never offered, a different/newer target, or
//     the grace window lapsed) — take a transaction advisory lock, count agents
//     still in flight, and if under maxConcurrent, stamp update_offered_at=NOW().
//
//   - exhausted: the agent has already been offered this same target
//     maxAttempts times and is still below it — return false without claiming.
//     It will never install (e.g. an old agent whose self-update is broken), and
//     re-offering it every grace period would pin a slot forever. A new target
//     or reaching the target resets the count; a manual force-update (which
//     never goes through here) bypasses it.
//
// maxConcurrent == 0 means unlimited (the count is skipped); maxAttempts == 0
// means no cap. The advisory lock is only taken on a genuine claim attempt, so
// the common renew/idle heartbeats do not serialize.
func (s *Store) ClaimUpdateSlot(ctx context.Context, agentID, target string, maxConcurrent, maxAttempts int, grace time.Duration) (bool, error) {
	graceSecs := int64(grace.Seconds())

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	// Cheap pre-check: is this agent already in flight for this exact target?
	var withinGrace bool
	var attempts int
	if err := tx.QueryRow(ctx, `
		SELECT update_offered_at IS NOT NULL
		   AND update_offered_at > NOW() - ($2 * INTERVAL '1 second')
		   AND update_target_version = $3,
		       CASE WHEN update_target_version = $3 THEN update_attempts ELSE 0 END
		FROM agents WHERE id = $1`,
		agentID, graceSecs, target,
	).Scan(&withinGrace, &attempts); err != nil {
		return false, err
	}
	if withinGrace {
		return false, tx.Commit(ctx) // renew — still installing, send "" this tick
	}
	if maxAttempts > 0 && attempts >= maxAttempts {
		return false, tx.Commit(ctx) // exhausted — stop offering this target
	}

	// Genuine claim attempt: serialize so the concurrency cap is exact.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('agent_update_rollout'))`); err != nil {
		return false, err
	}

	if maxConcurrent > 0 {
		var inFlight int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM agents
			WHERE update_offered_at > NOW() - ($1 * INTERVAL '1 second')
			  AND id <> $2`,
			graceSecs, agentID,
		).Scan(&inFlight); err != nil {
			return false, err
		}
		if inFlight >= maxConcurrent {
			return false, tx.Commit(ctx) // budget full — wait its turn
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE agents SET update_offered_at = NOW(),
		       update_attempts = CASE WHEN update_target_version = $2 THEN update_attempts + 1 ELSE 1 END,
		       update_target_version = $2, updated_at = NOW()
		WHERE id = $1`, agentID, target); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// ReleaseUpdateSlot clears an agent's in-flight update marker, freeing its slot.
// Called once the agent reports a version at or above its target (success), or
// when it is no longer a rollout candidate. No-op when nothing is held.
func (s *Store) ReleaseUpdateSlot(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE agents SET update_offered_at = NULL, update_target_version = '', update_attempts = 0, updated_at = NOW()
		 WHERE id = $1 AND update_offered_at IS NOT NULL`, id)
	return err
}

// CountInFlightUpdates returns how many agents were offered an update within the
// grace window (i.e. are presumed still installing).
func (s *Store) CountInFlightUpdates(ctx context.Context, grace time.Duration) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agents WHERE update_offered_at > NOW() - ($1 * INTERVAL '1 second')`,
		int64(grace.Seconds()),
	).Scan(&n)
	return n, err
}

// MarkStaleAgents sets agents that haven't checked in recently to 'offline'.
func (s *Store) MarkStaleAgents(ctx context.Context, threshold time.Duration) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE agents SET status = 'offline', updated_at = NOW()
		WHERE status IN ('online', 'outdated') AND last_seen < NOW() - ($1 * INTERVAL '1 second')`,
		int64(threshold.Seconds()),
	)
	return err
}

func (s *Store) DeleteStaleAgents(ctx context.Context, days int) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM agents
		WHERE last_seen < NOW() - ($1 * INTERVAL '1 day')`,
		days,
	)
	return err
}

// --- Lab operations ---

type Lab struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Building    string    `json:"building"`
	Room        string    `json:"room"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

func (s *Store) CreateLab(ctx context.Context, l *Lab) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO labs (id, name, building, room, description)
		VALUES ($1, $2, $3, $4, $5)`,
		l.ID, l.Name, l.Building, l.Room, l.Description,
	)
	return err
}

func (s *Store) ListLabs(ctx context.Context) ([]Lab, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, building, room, description, created_at, updated_at FROM labs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var labs []Lab
	for rows.Next() {
		var l Lab
		if err := rows.Scan(&l.ID, &l.Name, &l.Building, &l.Room, &l.Description, &l.CreatedAt, &l.UpdatedAt); err != nil {
			return nil, err
		}
		labs = append(labs, l)
	}
	return labs, rows.Err()
}

func (s *Store) GetLab(ctx context.Context, id string) (*Lab, error) {
	l := &Lab{}
	err := s.pool.QueryRow(ctx, `SELECT id, name, building, room, description, created_at, updated_at FROM labs WHERE id = $1`, id).
		Scan(&l.ID, &l.Name, &l.Building, &l.Room, &l.Description, &l.CreatedAt, &l.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (s *Store) UpdateLab(ctx context.Context, l *Lab) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE labs SET name = $1, building = $2, room = $3, description = $4, updated_at = NOW()
		WHERE id = $5`,
		l.Name, l.Building, l.Room, l.Description, l.ID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (s *Store) DeleteLab(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM labs WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// --- Software mapping operations ---

type SoftwareMapping struct {
	ID          int       `json:"id"`
	ExeName     string    `json:"exeName"`
	DisplayName string    `json:"displayName"`
	Category    string    `json:"category"`
	Publisher   string    `json:"publisher"`
	Family      string    `json:"family"`
	Source      string    `json:"source"`
	Ignored     bool      `json:"ignored"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

func (s *Store) ListMappings(ctx context.Context) ([]SoftwareMapping, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, exe_name, display_name, category, publisher, family, source, ignored, created_at, updated_at
		FROM software_mappings ORDER BY exe_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var mappings []SoftwareMapping
	for rows.Next() {
		var m SoftwareMapping
		if err := rows.Scan(&m.ID, &m.ExeName, &m.DisplayName, &m.Category, &m.Publisher, &m.Family, &m.Source, &m.Ignored, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		mappings = append(mappings, m)
	}
	return mappings, rows.Err()
}

func (s *Store) UpsertMapping(ctx context.Context, m *SoftwareMapping) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO software_mappings (exe_name, display_name, category, publisher, family, source, ignored)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (exe_name) DO UPDATE SET
			display_name = EXCLUDED.display_name,
			category = EXCLUDED.category,
			publisher = EXCLUDED.publisher,
			family = EXCLUDED.family,
			source = EXCLUDED.source,
			ignored = EXCLUDED.ignored,
			updated_at = NOW()`,
		m.ExeName, m.DisplayName, m.Category, m.Publisher, m.Family, m.Source, m.Ignored,
	)
	return err
}

// GetMappingsMap returns all mappings keyed by lowercase exe name for fast lookup.
func (s *Store) GetMappingsMap(ctx context.Context) (map[string]*SoftwareMapping, error) {
	mappings, err := s.ListMappings(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]*SoftwareMapping, len(mappings))
	for i := range mappings {
		m[strings.ToLower(mappings[i].ExeName)] = &mappings[i]
	}
	return m, nil
}

// GetIgnoredExeNames returns all exe names marked as ignored.
func (s *Store) GetIgnoredExeNames(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT exe_name FROM software_mappings WHERE ignored = true ORDER BY exe_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// DiscoveredApp carries the app/category labels an agent already attached to a
// metric line for an exe the server hasn't catalogued yet. The agent has
// already run its own software-map.json/PE-metadata resolution by the time a
// line reaches here, so seeding from it — rather than a blank placeholder —
// means an exe the agent already recognizes (e.g. POWERPNT.EXE) lands
// pre-filled instead of starting from scratch on every host that reports it.
// This is a hint only: the row still gets source="auto", which never rewrites
// the metric line (see applyServerMappings) until a human reviews and
// promotes it to "manual".
type DiscoveredApp struct {
	DisplayName string
	Category    string
}

// BatchAutoInsertMappings inserts multiple unknown exe names in a single query,
// seeding display_name/category from the agent-reported hint when available
// and falling back to the raw exe name / "Unknown" when it isn't.
// Uses ON CONFLICT DO NOTHING so existing entries are unaffected.
func (s *Store) BatchAutoInsertMappings(ctx context.Context, discovered map[string]DiscoveredApp) error {
	if len(discovered) == 0 {
		return nil
	}
	args := make([]interface{}, 0, len(discovered)*3)
	placeholders := make([]string, 0, len(discovered))
	i := 1
	for name, hint := range discovered {
		display := hint.DisplayName
		if display == "" {
			display = name
		}
		category := hint.Category
		if category == "" {
			category = "Unknown"
		}
		placeholders = append(placeholders, fmt.Sprintf("($%d, $%d, $%d, '', '', 'auto', false)", i, i+1, i+2))
		args = append(args, name, display, category)
		i += 3
	}
	query := `INSERT INTO software_mappings (exe_name, display_name, category, publisher, family, source, ignored) VALUES ` +
		strings.Join(placeholders, ", ") +
		` ON CONFLICT (exe_name) DO NOTHING`
	_, err := s.pool.Exec(ctx, query, args...)
	return err
}

// SetMappingIgnored updates only the ignored field for a mapping.
func (s *Store) SetMappingIgnored(ctx context.Context, id int, ignored bool) error {
	tag, err := s.pool.Exec(ctx, `UPDATE software_mappings SET ignored = $1, updated_at = NOW() WHERE id = $2`, ignored, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (s *Store) DeleteMapping(ctx context.Context, id int) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM software_mappings WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// GetMappingsAsAgentJSON returns mappings in the format agents expect (software-map.json style).
func (s *Store) GetMappingsAsAgentJSON(ctx context.Context) (map[string]interface{}, error) {
	mappings, err := s.ListMappings(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[string]interface{})
	entries := make(map[string]map[string]string)
	for _, m := range mappings {
		if m.Ignored {
			continue
		}
		entry := map[string]string{
			"displayName": m.DisplayName,
			"category":    m.Category,
			"publisher":   m.Publisher,
		}
		if m.Family != "" {
			entry["family"] = m.Family
		}
		entries[m.ExeName] = entry
	}
	result["_version"] = "server-managed"
	result["mappings"] = entries
	return result, nil
}

// --- Prometheus target helpers ---

// AgentTarget is a Prometheus file_sd_configs target entry.
type AgentTarget struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// GetPrometheusTargets returns all online agents formatted for file_sd_configs.
func (s *Store) GetPrometheusTargets(ctx context.Context) ([]AgentTarget, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.hostname, a.ip_address, a.port, COALESCE(l.name, '') as lab_name, COALESCE(l.building, '') as building, COALESCE(l.room, '') as room
		FROM agents a
		LEFT JOIN labs l ON a.lab_id = l.id
		WHERE a.status IN ('online', 'outdated')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var targets []AgentTarget
	for rows.Next() {
		var hostname, ip string
		var port int
		var labName, building, room string
		if err := rows.Scan(&hostname, &ip, &port, &labName, &building, &room); err != nil {
			return nil, err
		}

		// Prefer IP if available, fall back to hostname.
		addr := hostname
		if ip != "" {
			addr = ip
		}
		target := fmt.Sprintf("%s:%d", addr, port)

		labels := map[string]string{
			"hostname": hostname,
		}
		if labName != "" {
			labels["lab"] = labName
		}
		if building != "" {
			labels["building"] = building
		}
		if room != "" {
			labels["room"] = room
		}

		targets = append(targets, AgentTarget{
			Targets: []string{target},
			Labels:  labels,
		})
	}
	return targets, rows.Err()
}

// GetAgentLabInfo returns the lab name, building, and room for an agent by ID.
// All three return empty string if the agent has no lab assignment.
func (s *Store) GetAgentLabInfo(ctx context.Context, agentID string) (labName, building, room string, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(l.name, ''), COALESCE(l.building, ''), COALESCE(l.room, '')
		FROM agents a
		LEFT JOIN labs l ON a.lab_id = l.id
		WHERE a.id = $1`, agentID).Scan(&labName, &building, &room)
	return
}

// --- System settings ---

type SystemSettings struct {
	HeartbeatIntervalSeconds int `json:"heartbeatIntervalSeconds"`
	UpdateIntervalSeconds    int `json:"updateIntervalSeconds"`
	StaleTimeoutDays         int `json:"staleTimeoutDays"`
	// IdleThresholdSeconds: seconds without keyboard/mouse input before an agent
	// stops counting foreground (active) time. 0 disables idle exclusion.
	IdleThresholdSeconds   int    `json:"idleThresholdSeconds"`
	MinAgentVersion        string `json:"minAgentVersion"`
	MaintenanceWindowStart string `json:"maintenanceWindowStart"` // HH:mm
	MaintenanceWindowEnd   string `json:"maintenanceWindowEnd"`   // HH:mm

	// Staggered auto-update rollout. AutoUpdateEnabled is the master switch;
	// RolloutMaxConcurrent bounds how many agents may be installing at once
	// (0 = unlimited); RolloutGraceSeconds is how long a slot is held before an
	// unfinished update is assumed stuck and the slot is freed;
	// TargetAgentVersion pins the rollout target ("" = auto-track the newest
	// installer on disk, per platform).
	AutoUpdateEnabled    bool   `json:"autoUpdateEnabled"`
	RolloutMaxConcurrent int    `json:"rolloutMaxConcurrent"`
	RolloutGraceSeconds  int    `json:"rolloutGraceSeconds"`
	TargetAgentVersion   string `json:"targetAgentVersion"`
}

func (s *Store) GetSettings(ctx context.Context) (*SystemSettings, error) {
	rows, err := s.pool.Query(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	settings := &SystemSettings{
		HeartbeatIntervalSeconds: 120,
		UpdateIntervalSeconds:    3600,
		StaleTimeoutDays:         90,
		IdleThresholdSeconds:     900,
		MinAgentVersion:          "0.1.0",
		MaintenanceWindowStart:   "22:00",
		MaintenanceWindowEnd:     "04:00",
		AutoUpdateEnabled:        false,
		RolloutMaxConcurrent:     20,
		RolloutGraceSeconds:      900,
		TargetAgentVersion:       "",
	}

	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		switch key {
		case "heartbeat_interval_seconds":
			fmt.Sscanf(value, "%d", &settings.HeartbeatIntervalSeconds)
		case "update_interval_seconds":
			fmt.Sscanf(value, "%d", &settings.UpdateIntervalSeconds)
		case "stale_timeout_days":
			fmt.Sscanf(value, "%d", &settings.StaleTimeoutDays)
		case "idle_threshold_seconds":
			fmt.Sscanf(value, "%d", &settings.IdleThresholdSeconds)
		case "min_agent_version":
			settings.MinAgentVersion = value
		case "maintenance_window_start":
			settings.MaintenanceWindowStart = value
		case "maintenance_window_end":
			settings.MaintenanceWindowEnd = value
		case "auto_update_enabled":
			settings.AutoUpdateEnabled = value == "true"
		case "rollout_max_concurrent":
			fmt.Sscanf(value, "%d", &settings.RolloutMaxConcurrent)
		case "rollout_grace_seconds":
			fmt.Sscanf(value, "%d", &settings.RolloutGraceSeconds)
		case "target_agent_version":
			settings.TargetAgentVersion = value
		}
	}
	return settings, rows.Err()
}

func (s *Store) UpdateSettings(ctx context.Context, settings *SystemSettings) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	upsert := `INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, NOW()) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`

	updates := map[string]string{
		"heartbeat_interval_seconds": fmt.Sprintf("%d", settings.HeartbeatIntervalSeconds),
		"update_interval_seconds":    fmt.Sprintf("%d", settings.UpdateIntervalSeconds),
		"stale_timeout_days":         fmt.Sprintf("%d", settings.StaleTimeoutDays),
		"idle_threshold_seconds":     fmt.Sprintf("%d", settings.IdleThresholdSeconds),
		"min_agent_version":          settings.MinAgentVersion,
		"maintenance_window_start":   settings.MaintenanceWindowStart,
		"maintenance_window_end":     settings.MaintenanceWindowEnd,
		"auto_update_enabled":        fmt.Sprintf("%t", settings.AutoUpdateEnabled),
		"rollout_max_concurrent":     fmt.Sprintf("%d", settings.RolloutMaxConcurrent),
		"rollout_grace_seconds":      fmt.Sprintf("%d", settings.RolloutGraceSeconds),
		"target_agent_version":       settings.TargetAgentVersion,
	}

	for k, v := range updates {
		if _, err := tx.Exec(ctx, upsert, k, v); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// --- User mapping operations ---

// UserMapping is one admin-configured rule for a raw OS username. Pattern is
// matched case-insensitively against the username as it appears in metrics and
// may contain "*" wildcards. Ignored drops the account from all tracking;
// CanonicalUser merges it into another identity (e.g. a macOS shortname into
// its domain account).
type UserMapping struct {
	ID            int       `json:"id"`
	Pattern       string    `json:"pattern"`
	CanonicalUser string    `json:"canonicalUser"`
	DisplayName   string    `json:"displayName"`
	Notes         string    `json:"notes"`
	Source        string    `json:"source"`
	Ignored       bool      `json:"ignored"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

func (s *Store) ListUserMappings(ctx context.Context) ([]UserMapping, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, pattern, canonical_user, display_name, notes, source, ignored, created_at, updated_at
		FROM user_mappings ORDER BY ignored DESC, pattern`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var mappings []UserMapping
	for rows.Next() {
		var m UserMapping
		if err := rows.Scan(&m.ID, &m.Pattern, &m.CanonicalUser, &m.DisplayName, &m.Notes, &m.Source, &m.Ignored, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		mappings = append(mappings, m)
	}
	return mappings, rows.Err()
}

// UpsertUserMapping inserts or replaces the rule for m.Pattern. Patterns are
// stored lowercased so that lookups and uniqueness are case-insensitive.
func (s *Store) UpsertUserMapping(ctx context.Context, m *UserMapping) error {
	pattern := strings.ToLower(strings.TrimSpace(m.Pattern))
	canonical := strings.ToLower(strings.TrimSpace(m.CanonicalUser))
	source := m.Source
	if source == "" {
		source = "manual"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_mappings (pattern, canonical_user, display_name, notes, source, ignored)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (pattern) DO UPDATE SET
			canonical_user = EXCLUDED.canonical_user,
			display_name = EXCLUDED.display_name,
			notes = EXCLUDED.notes,
			source = EXCLUDED.source,
			ignored = EXCLUDED.ignored,
			updated_at = NOW()`,
		pattern, canonical, m.DisplayName, m.Notes, source, m.Ignored,
	)
	return err
}

func (s *Store) DeleteUserMapping(ctx context.Context, id int) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM user_mappings WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (s *Store) SetUserMappingIgnored(ctx context.Context, id int, ignored bool) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE user_mappings SET ignored = $2, updated_at = NOW() WHERE id = $1`, id, ignored)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// IgnoreUserPattern marks a username as ignored, creating the rule if needed.
// Used by the quick-ignore action on the reports and users pages.
func (s *Store) IgnoreUserPattern(ctx context.Context, pattern, notes string) error {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return errors.New("pattern is required")
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_mappings (pattern, canonical_user, display_name, notes, source, ignored)
		VALUES ($1, '', '', $2, 'quick-ignore', true)
		ON CONFLICT (pattern) DO UPDATE SET ignored = true, updated_at = NOW()`,
		p, notes)
	return err
}

// GetUserStripDomain reports whether domain-prefix stripping (COLGATE\jdoe →
// jdoe) is enabled. Defaults to true when the setting has never been written.
func (s *Store) GetUserStripDomain(ctx context.Context) (bool, error) {
	var value string
	err := s.pool.QueryRow(ctx, `SELECT value FROM settings WHERE key = 'user_strip_domain'`).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	return value != "false", nil
}

func (s *Store) SetUserStripDomain(ctx context.Context, enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO settings (key, value, updated_at) VALUES ('user_strip_domain', $1, NOW())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, value)
	return err
}
