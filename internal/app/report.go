package app

import (
	"context"
	"fmt"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/worker"
)

// Report is everything the status page, Check Connection and /healthz answer
// from. It is assembled from cached state and cheap file checks, so it is safe
// to render on every page load.
type Report struct {
	Version       string
	StartedAt     time.Time
	Settings      config.Settings
	SettingsError string

	// Problem is the reason the plugin cannot serve a request right now, in
	// operator-facing words. Empty means healthy.
	Problem string

	// Worker describes the Node worker, when the settings need one.
	Worker       *worker.Status
	WorkerError  string
	WorkerAlive  int
	WorkerSize   int
	WorkerScript string

	// Node and npm versions on the host.
	NodeVersion string
	NodeError   string
	NpmVersion  string
	NpmError    string

	// Dependencies is the last installed package set.
	Dependencies   map[string]string
	DependenciesAt time.Time
	DepsInstalled  bool
	Installing     bool
	InstallError   string
	InstallNote    string

	// Warm is the most recent model warm-up result.
	Warm      map[string]worker.WarmEngineInfo
	WarmAt    time.Time
	WarmError string

	Records        []Record
	Requests       int64
	AudioSeconds   float64
	LastError      string
	EndpointInUse  bool
	AlignLanguages []string
	// ListenError is why the plugin's own endpoint is not answering.
	ListenError string
}

// AlignLanguages are the languages Desert Ant Align corrects timings for;
// other languages pass through with the recognizer's own timings.
var AlignLanguages = []string{"de", "en", "es", "fr", "it", "ja", "ko", "pt", "zh"}

// nodeCheckTTL is how long a probed node version is trusted.
const nodeCheckTTL = 5 * time.Minute

// Report assembles the current state.
func (a *App) Report(ctx context.Context) Report {
	a.mu.RLock()
	settings := a.settings
	report := Report{
		Version:        a.opts.Version,
		StartedAt:      a.startedAt,
		Settings:       settings,
		SettingsError:  a.settingsError,
		WorkerAlive:    0,
		WorkerSize:     settings.WorkerConcurrency,
		WorkerScript:   settings.ScriptPath(),
		Records:        append([]Record(nil), a.records...),
		Requests:       a.totalRequests,
		AudioSeconds:   a.totalAudioSecs,
		LastError:      a.lastErr,
		EndpointInUse:  settings.Engine == config.EngineEndpoint,
		AlignLanguages: AlignLanguages,
		InstallError:   a.installError,
		InstallNote:    a.installNote,
		Installing:     a.provisioning,
		WarmAt:         a.warmAt,
		WarmError:      a.warmError,
		DepsInstalled:  engine.DependenciesInstalled(settings),
	}
	if a.warmResult != nil {
		report.Warm = a.warmResult.Engines
	}
	if installed, err := engine.Installed(settings); err == nil {
		report.Dependencies = installed.Packages
		report.DependenciesAt = installed.InstalledAt
	}
	report.WorkerError = a.workerError
	report.ListenError = a.listenError
	a.mu.RUnlock()

	if settings.NeedsWorker() {
		report.NodeVersion, report.NodeError = a.nodeVersions(ctx)
	}
	if pipe := a.Pipeline(); pipe != nil {
		if err := pipe.Ready(); err != nil {
			report.Problem = err.Error()
		}
	} else {
		report.Problem = "the plugin has no pipeline yet"
	}
	if settings.NeedsWorker() {
		report.Worker = a.workerReport(ctx)
		report.WorkerAlive = a.alive()
	}
	if report.Problem == "" {
		report.Problem = a.readinessProblem(report)
	}
	return report
}

func (a *App) alive() int {
	a.mu.RLock()
	pool := a.pool
	a.mu.RUnlock()
	if pool == nil {
		return 0
	}
	return pool.Alive()
}

// workerReport pings the worker for its self-description, recording why it
// could not be reached when the ping fails.
func (a *App) workerReport(ctx context.Context) *worker.Status {
	a.mu.RLock()
	pool := a.pool
	a.mu.RUnlock()
	if pool == nil {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status, err := pool.Status(probeCtx)
	a.mu.Lock()
	if err != nil {
		a.workerError = err.Error()
	} else {
		a.workerError = ""
	}
	a.mu.Unlock()
	return status
}

// readinessProblem explains, in the operator's terms, what is missing before a
// request can succeed.
func (a *App) readinessProblem(report Report) string {
	if report.SettingsError != "" {
		return "The saved settings are invalid: " + report.SettingsError
	}
	if report.ListenError != "" {
		return "The plugin's own endpoint is not listening: " + report.ListenError
	}
	if report.Settings.Engine == config.EngineEndpoint {
		if report.Settings.ASREndpoint == "" {
			return "Engine is `endpoint`: set the base URL of your local transcription server (for example http://127.0.0.1:8000/v1)."
		}
		return ""
	}
	if !report.Settings.NeedsWorker() {
		return ""
	}
	if report.NodeError != "" {
		return fmt.Sprintf("Engine is `voz`: node is required on the Silo host. Check Connection: %s", report.NodeError)
	}
	if !engine.NodeSatisfies(report.NodeVersion) {
		return fmt.Sprintf("Engine is `voz`: node %d or newer is required, the host has %s.", engine.MinNodeMajor, report.NodeVersion)
	}
	if !report.DepsInstalled {
		if report.Installing || report.InstallError == "" {
			return "The worker packages are still being installed. Watch this page, or the plugin log, and re-run Check Connection shortly."
		}
		return "The worker packages are not installed: " + report.InstallError
	}
	if report.WorkerError != "" {
		return "The Node worker is not answering: " + report.WorkerError
	}
	if report.Worker == nil {
		return "The Node worker has not started yet."
	}
	for name, engineStatus := range report.Worker.Engines {
		if engineStatus.Error != "" {
			return fmt.Sprintf("The %s engine failed to load: %s", name, engineStatus.Error)
		}
	}
	if report.WarmError != "" {
		return "A model could not be loaded: " + report.WarmError
	}
	return ""
}

// nodeVersions probes node and npm, caching the answer briefly so a status
// page reload does not fork a process each time.
func (a *App) nodeVersions(ctx context.Context) (string, string) {
	a.mu.RLock()
	cachedAt := a.nodeCheckedAt
	cachedNode := a.nodeVersion
	cachedErr := a.nodeError
	a.mu.RUnlock()
	if !cachedAt.IsZero() && time.Since(cachedAt) < nodeCheckTTL {
		return cachedNode, cachedErr
	}

	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	version, err := engine.NodeVersion(probeCtx, a.Settings().NodePath)

	message := ""
	if err != nil {
		message = err.Error()
	}
	a.mu.Lock()
	a.nodeVersion = version
	a.nodeError = message
	a.nodeCheckedAt = time.Now()
	a.mu.Unlock()
	return version, message
}
