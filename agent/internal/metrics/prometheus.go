package metrics

import (
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "openlabstats"

var hostname string

func init() {
	var err error
	hostname, err = os.Hostname()
	if err != nil {
		slog.Warn("could not determine hostname for metrics", "err", err)
	}
}

// Metrics holds all Prometheus metric collectors for the agent.
type Metrics struct {
	AppUsageSeconds         *BaselineCounterVec
	AppForegroundSeconds    *BaselineCounterVec
	AppLaunches             *BaselineCounterVec
	AppActive               *prometheus.GaugeVec
	PrivilegeElevations     *BaselineCounterVec
	UserSessionActive       *prometheus.GaugeVec
	UserSessionDuration     *prometheus.GaugeVec
	UserSessionLogins       *BaselineCounterVec
	UserSessionSecondsTotal *BaselineCounterVec
	DeviceInfo              *prometheus.GaugeVec
	InstalledSoftware       *prometheus.GaugeVec
	ForegroundIdleSeconds   *BaselineCounterVec
	SessionHelpersConnected *prometheus.GaugeVec
	SessionHelpersDesired   *prometheus.GaugeVec
	HelperSpawnFailures     *BaselineCounterVec
	HelperExits             *BaselineCounterVec
	HelperSamplesRejected   *BaselineCounterVec

	baselines []*BaselineCounterVec
	handler   http.Handler

	// Push-mode release state (see baseline.go).
	pushMode      atomic.Bool
	deliveryMu    sync.Mutex
	hold          time.Duration
	deliveryID    uint64
	deliverySnaps map[uint64][]uint64
	now           func() time.Time // test clock; nil means time.Now
}

// New creates and registers all Prometheus metrics with the default (global) registry.
func New() *Metrics {
	return newMetrics(prometheus.DefaultRegisterer, prometheus.DefaultGatherer)
}

// NewForTest creates metrics backed by a fresh private registry so that
// concurrent test runs don't collide with the global registry.
func NewForTest() *Metrics {
	reg := prometheus.NewRegistry()
	return newMetrics(reg, reg)
}

func newMetrics(reg prometheus.Registerer, gatherer prometheus.Gatherer) *Metrics {
	// Note: app+user+hostname label combination creates series proportional to
	// (apps × users × machines). For typical lab deployments (50 apps, 500 users,
	// 100 machines) this stays under 2.5M series. Monitor Prometheus heap if scaling beyond that.
	m := &Metrics{
		AppUsageSeconds: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "app_usage_seconds_total",
				Help:      "Total seconds an application has been running.",
			},
			[]string{"app", "exe", "category", "user", "hostname"},
		)),
		AppForegroundSeconds: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "app_foreground_seconds_total",
				Help:      "Total seconds an application has been actively in the foreground.",
			},
			[]string{"app", "exe", "category", "user", "hostname"},
		)),
		AppLaunches: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "app_launches_total",
				Help:      "Total number of times an application has been launched.",
			},
			[]string{"app", "exe", "category", "user", "hostname"},
		)),
		PrivilegeElevations: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "privilege_elevations_total",
				Help:      "Total number of privilege-elevation launches: UAC-elevated processes on Windows, root escalations (sudo, admin authorization) on macOS.",
			},
			[]string{"app", "exe", "category", "user", "hostname"},
		)),
		AppActive: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "app_active",
				Help:      "Whether an application is currently running (1) or not (0).",
			},
			[]string{"app", "exe", "category", "user", "hostname"},
		),
		UserSessionActive: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "user_session_active",
				Help:      "Whether a user session is active (1) or not (0).",
			},
			[]string{"user", "hostname"},
		),
		UserSessionDuration: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "user_session_duration_seconds",
				Help:      "Duration of the current user session in seconds.",
			},
			[]string{"user", "hostname"},
		),
		UserSessionLogins: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "user_session_logins_total",
				Help:      "Total number of user login sessions.",
			},
			[]string{"user", "hostname"},
		)),
		UserSessionSecondsTotal: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "user_session_seconds_total",
				Help:      "Total seconds users have been signed in.",
			},
			[]string{"user", "hostname"},
		)),
		DeviceInfo: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "device_info",
				Help:      "Static device information as labels. Value is always 1.",
			},
			[]string{"hostname", "os_version", "os_build", "domain", "model", "manufacturer", "serial"},
		),
		InstalledSoftware: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "installed_software_info",
				Help:      "Installed software inventory. Value is always 1.",
			},
			[]string{"name", "version", "publisher", "hostname"},
		),
		ForegroundIdleSeconds: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "foreground_idle_seconds_total",
				Help:      "Seconds a foreground window was present but the user had been idle past the idle threshold (not credited as foreground time).",
			},
			[]string{"hostname"},
		)),
		SessionHelpersConnected: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "session_helpers_connected",
				Help:      "Number of per-session helper processes currently delivering fresh foreground/idle samples.",
			},
			[]string{"hostname"},
		),
		SessionHelpersDesired: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Namespace: namespace,
				Name:      "session_helpers_desired",
				Help:      "Number of attached user sessions that should have a session helper (disconnected and switched-away sessions excluded). Compare with session_helpers_connected.",
			},
			[]string{"hostname"},
		),
		HelperSpawnFailures: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "session_helper_spawn_failures_total",
				Help:      "Failed attempts to launch a session helper into a user session.",
			},
			[]string{"hostname"},
		)),
		HelperExits: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "session_helper_exits_total",
				Help:      "Session helper process exits (normal at logoff; a fast-rising count means helpers are dying).",
			},
			[]string{"hostname"},
		)),
		HelperSamplesRejected: NewBaselineCounterVec(prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: namespace,
				Name:      "session_helper_samples_rejected_total",
				Help:      "Helper samples dropped because the reported PID was not in the helper's session.",
			},
			[]string{"hostname"},
		)),
	}

	reg.MustRegister(
		m.AppUsageSeconds.Vec(),
		m.AppForegroundSeconds.Vec(),
		m.AppLaunches.Vec(),
		m.AppActive,
		m.PrivilegeElevations.Vec(),
		m.UserSessionActive,
		m.UserSessionDuration,
		m.UserSessionLogins.Vec(),
		m.UserSessionSecondsTotal.Vec(),
		m.DeviceInfo,
		m.InstalledSoftware,
		m.ForegroundIdleSeconds.Vec(),
		m.SessionHelpersConnected,
		m.SessionHelpersDesired,
		m.HelperSpawnFailures.Vec(),
		m.HelperExits.Vec(),
		m.HelperSamplesRejected.Vec(),
	)

	m.baselines = []*BaselineCounterVec{
		m.AppUsageSeconds,
		m.AppForegroundSeconds,
		m.AppLaunches,
		m.PrivilegeElevations,
		m.UserSessionLogins,
		m.UserSessionSecondsTotal,
		m.ForegroundIdleSeconds,
		m.HelperSpawnFailures,
		m.HelperExits,
		m.HelperSamplesRejected,
	}
	m.handler = promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{})

	return m
}

// Hostname returns the cached hostname.
func Hostname() string {
	return hostname
}
