import { useState, useEffect } from 'react';
import { getSettings, updateSettings, getRolloutStatus } from '../../api';

export default function Settings() {
  const [settings, setSettings] = useState({
    heartbeatIntervalSeconds: 120,
    updateIntervalSeconds: 3600,
    staleTimeoutDays: 90,
    idleThresholdSeconds: 900,
    minAgentVersion: '0.1.0',
    maintenanceWindowStart: '',
    maintenanceWindowEnd: '',
    autoUpdateEnabled: false,
    rolloutMaxConcurrent: 20,
    rolloutGraceSeconds: 900,
    targetAgentVersion: '',
  });
  const [loading, setLoading] = useState(true);
  // Only true once getSettings() succeeded. Save PUTs the whole object, so the
  // form must never be savable while it holds the hard-coded defaults.
  const [loaded, setLoaded] = useState(false);
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState(null);
  const [error, setError] = useState(null);
  const [rollout, setRollout] = useState(null);

  useEffect(() => {
    fetchSettings();
    getRolloutStatus().then(setRollout).catch(() => setRollout(false));
  }, []);

  const fetchSettings = async () => {
    setLoading(true);
    setError(null);
    try {
      const data = await getSettings();
      setSettings(data);
      setLoaded(true);
    } catch (err) {
      setError("Failed to load settings: " + err.message);
    } finally {
      setLoading(false);
    }
  };

  const handleSave = async (e) => {
    e.preventDefault();
    if (!loaded) return;
    setSaving(true);
    setMessage(null);
    setError(null);
    try {
      await updateSettings(settings);
      setMessage("Settings saved successfully. Agents will pick up changes on their next heartbeat.");
    } catch (err) {
      setError("Failed to save settings: " + err.message);
    } finally {
      setSaving(false);
    }
  };

  if (loading) return <div className="loading">Loading settings…</div>;

  if (!loaded) {
    return (
      <div className="settings-page">
        <h2>Agent & Fleet Settings</h2>
        {error && <div className="error-banner">{error}</div>}
        <button type="button" onClick={fetchSettings}>Retry</button>
      </div>
    );
  }

  return (
    <div className="settings-page">
      <h2>Agent & Fleet Settings</h2>
      <p>Global configuration pushed to all agents during registration/heartbeat.</p>

      {message && <div className="success-banner">{message}</div>}
      {error && <div className="error-banner">{error}</div>}

      <form onSubmit={handleSave} className="form-stack card">
        <section>
          <h3>Communication</h3>
          <label>
            Heartbeat Interval (seconds)
            <p className="hint">How often agents check in and report status.</p>
            <input 
              type="number" 
              value={settings.heartbeatIntervalSeconds} 
              onChange={e => setSettings({...settings, heartbeatIntervalSeconds: parseInt(e.target.value) || 120})} 
            />
          </label>
        </section>

        <section>
          <h3>Activity</h3>
          <label>
            Idle threshold (minutes)
            <p className="hint">Foreground (active) time stops counting after this long without keyboard or mouse input. 0 disables. Requires agent 0.6.0+.</p>
            <input
              type="number"
              min="0"
              max="1440"
              step="1"
              value={Math.round((settings.idleThresholdSeconds ?? 900) / 60)}
              onChange={e => {
                // 0 is valid (disables idle exclusion), so don't use `|| default`.
                const n = parseInt(e.target.value, 10);
                setSettings({...settings, idleThresholdSeconds: isNaN(n) ? 900 : n * 60});
              }}
            />
          </label>
        </section>

        <section>
          <h3>Updates & Scans</h3>
          <label>
            Update Check Interval (seconds)
            <p className="hint">
              Not yet enforced by the agent — saving this has no effect. Each agent's
              inventory scan cadence is set locally via <code>scanInterval</code> in its
              own <code>agent.yaml</code> (default 1h).
            </p>
            <input
              type="number"
              value={settings.updateIntervalSeconds}
              onChange={e => setSettings({...settings, updateIntervalSeconds: parseInt(e.target.value) || 3600})}
              disabled
            />
          </label>
          <label>
            Minimum Required Agent Version
            <p className="hint">Agents below this version are flagged "out of date" in the fleet list. This is just a display flag — automatic rollout is controlled separately below.</p>
            <input
              type="text"
              value={settings.minAgentVersion}
              onChange={e => setSettings({...settings, minAgentVersion: e.target.value})}
            />
          </label>
        </section>

        <section>
          <h3>Automatic Updates</h3>
          <label style={{ display: 'flex', alignItems: 'center', gap: '0.5rem', flexDirection: 'row' }}>
            <input
              type="checkbox"
              checked={!!settings.autoUpdateEnabled}
              onChange={e => setSettings({...settings, autoUpdateEnabled: e.target.checked})}
              style={{ width: 'auto' }}
            />
            Enable staggered auto-update rollout
          </label>
          <p className="hint">
            When on, the server gradually rolls agents forward to the newest published
            installer (macOS and Windows tracked independently), a few at a time, only
            during the maintenance window below. Leave off to freeze the fleet.
          </p>
          <label>
            Max Concurrent Updates
            <p className="hint">How many agents may be installing at once (0 = unlimited). Keep low to avoid overloading the server with simultaneous downloads.</p>
            <input
              type="number"
              value={settings.rolloutMaxConcurrent ?? 20}
              onChange={e => setSettings({...settings, rolloutMaxConcurrent: parseInt(e.target.value) || 0})}
            />
          </label>
          <label>
            Target Version Pin (optional)
            <p className="hint">Leave blank to auto-track the newest installer. Set to a specific version to pin/pause a rollout (agents above it are left alone).</p>
            <input
              type="text"
              placeholder="(auto — newest installer)"
              value={settings.targetAgentVersion || ''}
              onChange={e => setSettings({...settings, targetAgentVersion: e.target.value})}
            />
          </label>
          <RolloutStatusCard rollout={rollout} />
        </section>

        <section>
          <h3>Fleet Maintenance</h3>
          <p className="hint">Auto-update rollouts only run inside this window. Leave both blank to allow updates at any time.</p>
          <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: '1rem' }}>
            <label>
              Maintenance Window Start
              <input
                type="time"
                value={settings.maintenanceWindowStart || ''}
                onChange={e => setSettings({...settings, maintenanceWindowStart: e.target.value})}
              />
            </label>
            <label>
              Maintenance Window End
              <input
                type="time"
                value={settings.maintenanceWindowEnd || ''}
                onChange={e => setSettings({...settings, maintenanceWindowEnd: e.target.value})}
              />
            </label>
          </div>
          <label style={{ marginTop: '1rem' }}>
            Stale Agent Timeout (days)
            <p className="hint">Agents are shown as "offline" within minutes of going quiet (separate from this setting). Past this many days with no check-in, they are permanently deleted from the database — there is no undo.</p>
            <input
              type="number"
              min="0"
              value={settings.staleTimeoutDays}
              onChange={e => {
                // Unlike the other numeric fields on this form, 0 here is a
                // valid, documented value (see this field's own hint above:
                // never auto-delete), not just an empty/unset placeholder —
                // `parseInt(e.target.value) || 90` would silently coerce a
                // deliberately-typed 0 back to 90 on every keystroke, since
                // 0 is falsy in JS, making that setting unreachable from
                // this form.
                const n = parseInt(e.target.value, 10);
                setSettings({...settings, staleTimeoutDays: isNaN(n) ? 90 : n});
              }}
            />
          </label>
        </section>

        <div className="form-actions">
          <button type="submit" className="primary" disabled={saving}>
            {saving ? 'Saving...' : 'Save Settings'}
          </button>
        </div>
      </form>
    </div>
  );
}

// RolloutStatusCard shows live per-platform update progress from
// GET /agents/rollout-status so an operator can watch a rollout drain.
function RolloutStatusCard({ rollout }) {
  if (rollout === null) return <p className="hint">Loading rollout status…</p>;
  if (rollout === false) return <p className="hint">Rollout status unavailable.</p>;
  const platforms = rollout.platforms || [];
  if (platforms.length === 0) return <p className="hint">No agents enrolled yet.</p>;

  const barStyle = { height: 8, borderRadius: 4, background: 'var(--border)', overflow: 'hidden', display: 'flex' };
  return (
    <div style={{ marginTop: '0.75rem', border: '1px solid var(--border)', borderRadius: 8, padding: '0.9rem' }}>
      <div style={{ fontSize: 13, color: 'var(--text-dim)', marginBottom: '0.6rem' }}>
        Rollout progress — {rollout.inFlightGlobal} installing now
        {rollout.maxConcurrent > 0 ? ` (max ${rollout.maxConcurrent})` : ' (unlimited)'}
      </div>
      {platforms.map(p => {
        const total = p.total || 1;
        const pct = n => `${Math.round((n / total) * 100)}%`;
        return (
          <div key={p.platform} style={{ marginBottom: '0.7rem' }}>
            <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 13, marginBottom: 3 }}>
              <span>{p.platform} → <strong>{p.target || '—'}</strong></span>
              <span style={{ color: 'var(--text-dim)' }}>
                {p.updated}/{p.total} updated{p.updating ? `, ${p.updating} updating` : ''}{p.pending ? `, ${p.pending} pending` : ''}{p.failed ? `, ${p.failed} failed` : ''}
              </span>
            </div>
            <div style={barStyle}>
              <div style={{ width: pct(p.updated), background: 'var(--success)' }} title={`updated: ${p.updated}`} />
              <div style={{ width: pct(p.updating), background: 'var(--warning)' }} title={`updating: ${p.updating}`} />
              <div style={{ width: pct(p.pending), background: 'var(--border)' }} title={`pending: ${p.pending}`} />
              <div style={{ width: pct(p.failed || 0), background: 'var(--danger)' }} title={`failed: ${p.failed || 0}`} />
            </div>
            {p.failedHosts?.length > 0 && (
              <div className="hint" style={{ marginTop: 4 }}>
                Gave up after {rollout.maxAttempts} attempts — reinstall manually or Force Update:{' '}
                {p.failedHosts.join(', ')}
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}
