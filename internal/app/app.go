// Package app holds the plugin's runtime: the settings the host sent, the
// Node worker pool, the pipeline the HTTP endpoint calls, and the small amount
// of state the status page and Check Connection report on.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/asr"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/pipeline"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/worker"
)

// maxRecords is how many recent requests the status page keeps.
const maxRecords = 20

// Record is one finished transcription request.
type Record struct {
	At            time.Time
	AudioSeconds  float64
	Engine        string
	RefineSeconds float64
	EngineSeconds float64
	TotalMillis   int64
	Words         int
	Cues          int
	Error         string
}

// Options configures an App.
type Options struct {
	// Version is the plugin version, shown on the status page.
	Version string
	// Log receives the plugin's own log lines.
	Log *slog.Logger
	// Reconfigured is signalled after settings change, so the caller can
	// rebind its listener.
	Reconfigured chan<- struct{}
}

// App is the plugin's runtime.
type App struct {
	opts Options

	mu             sync.RWMutex
	settings       config.Settings
	settingsError  string
	pool           *worker.Pool
	endpoint       *asr.Endpoint
	pipe           *pipeline.Pipeline
	records        []Record
	startedAt      time.Time
	installNote    string
	installError   string
	installDone    bool
	warmResult     *worker.WarmResult
	warmError      string
	warmAt         time.Time
	provisioning   bool
	lastErr        string
	totalRequests  int64
	totalAudioSecs float64
	nodeVersion    string
	nodeError      string
	nodeCheckedAt  time.Time
	workerError    string
	listenError    string
}

// New builds an App with the default settings, so the plugin answers
// health checks before an operator saves anything.
func New(opts Options) *App {
	app := &App{
		opts:      opts,
		startedAt: time.Now(),
	}
	settings := config.Resolve()
	app.settings = settings
	app.apply(settings, nil)
	return app
}

// Version returns the plugin version.
func (a *App) Version() string { return a.opts.Version }

func (a *App) log() *slog.Logger {
	if a.opts.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return a.opts.Log
}

// Settings returns the settings currently in force.
func (a *App) Settings() config.Settings {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.settings
}

// Pipeline returns the pipeline requests run through.
func (a *App) Pipeline() *pipeline.Pipeline {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pipe
}

// Configure implements the host's Runtime.Configure. It never rejects settings
// an operator typed: a bad value is reported by Check Connection instead of
// leaving the plugin unable to start.
func (a *App) Configure(ctx context.Context, entries []*pluginv1.ConfigEntry) error {
	settings, err := config.Load(entries)
	if err != nil {
		// Keep running with what we have and let the check explain.
		a.mu.Lock()
		a.settingsError = err.Error()
		a.mu.Unlock()
		a.log().Warn("plugin settings were rejected", "error", err)
		return nil
	}

	a.mu.Lock()
	a.settings = settings
	a.settingsError = ""
	a.mu.Unlock()
	a.log().Info("configured",
		"engine", settings.Engine,
		"refine", settings.Refine,
		"listen", fmt.Sprintf("%s:%d", settings.ListenHost, settings.ListenPort),
		"data_dir", settings.DataDir,
		"model_dir", settings.ModelDir,
	)

	if err := engine.StageWorker(settings); err != nil {
		a.setInstallNote(err.Error())
		a.log().Error("stage worker", "error", err)
	} else {
		a.setInstallNote("")
	}

	a.apply(settings, entries)
	if a.opts.Reconfigured != nil {
		select {
		case a.opts.Reconfigured <- struct{}{}:
		default:
		}
	}
	return nil
}

// apply rebuilds the worker pool and pipeline for the given settings. The old
// worker processes are stopped, since their engines and model directory may
// have changed.
func (a *App) apply(settings config.Settings, _ []*pluginv1.ConfigEntry) {
	a.mu.Lock()
	previous := a.pool
	a.pool = nil
	a.endpoint = nil
	a.pipe = nil
	a.mu.Unlock()
	if previous != nil {
		previous.Close()
	}

	var pool *worker.Pool
	if settings.NeedsWorker() {
		pool = worker.NewPool(worker.Options{
			NodePath:        settings.NodePath,
			ScriptPath:      settings.ScriptPath(),
			Dir:             settings.WorkerDir(),
			ModelDir:        settings.CacheDir(),
			Engines:         settings.Engines(),
			AppID:           settings.AppID,
			LicenseEndpoint: settings.LicenseEndpoint,
			NodeOptions:     []string{"--max-old-space-size=4096"},
			Log:             a.log(),
			ReadyTimeout:    90 * time.Second,
		}, settings.WorkerConcurrency)
	}

	var endpoint *asr.Endpoint
	if settings.Engine == config.EngineEndpoint {
		endpoint = &asr.Endpoint{
			BaseURL: settings.ASREndpoint,
			Model:   settings.ASREndpointModel,
			APIKey:  settings.ASREndpointAPIKey,
			Timeout: time.Duration(settings.RequestTimeoutSeconds) * time.Second,
		}
	}

	a.mu.Lock()
	a.settings = settings
	a.pool = pool
	a.endpoint = endpoint
	a.pipe = &pipeline.Pipeline{
		Settings: settings,
		Workers:  pool,
		Endpoint: endpoint,
		Log:      a.log(),
	}
	a.mu.Unlock()
}

// Start runs the work that must not block the host: staging the worker,
// installing the packages, and loading the models. Everything here is also
// reachable from the Warm task and reported on the status page.
func (a *App) Start(ctx context.Context) {
	settings := a.Settings()
	if !settings.NeedsWorker() {
		return
	}
	if err := a.stage(); err != nil {
		a.log().Error("stage worker", "error", err)
	}
	go func() {
		if settings.AutoProvision && !engine.DependenciesInstalled(settings) {
			if err := a.Install(ctx); err != nil {
				a.log().Error("installing worker packages", "error", err)
			}
		}
		if settings.KeepWarm {
			if _, err := a.Warm(ctx); err != nil {
				a.log().Warn("warming models", "error", err)
			}
		}
	}()
}

// stage copies the packaged worker into the data directory. It runs on every
// start, so a plugin update or an engine change is picked up before anything
// tries to run the worker.
func (a *App) stage() error {
	settings := a.Settings()
	if !settings.NeedsWorker() {
		return nil
	}
	if err := engine.StageWorker(settings); err != nil {
		a.setInstallNote(err.Error())
		return err
	}
	a.setInstallNote("")
	return nil
}

// Install stages the worker and installs its Node packages.
func (a *App) Install(ctx context.Context) error {
	settings := a.Settings()
	if !settings.NeedsWorker() {
		a.setInstallNote("no worker is needed for the current settings")
		return nil
	}
	a.mu.Lock()
	if a.provisioning {
		a.mu.Unlock()
		return errors.New("an installation is already running")
	}
	a.provisioning = true
	a.installError = ""
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.provisioning = false
		a.mu.Unlock()
	}()

	a.log().Info("installing worker packages", "dir", settings.WorkerDir(), "engine", settings.Engine)
	output, err := engine.InstallDependencies(ctx, settings)
	if err != nil {
		a.mu.Lock()
		a.installError = fmt.Sprintf("%v", err)
		a.installNote = output
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	a.installError = ""
	a.installDone = true
	a.installNote = output
	a.mu.Unlock()
	a.log().Info("worker packages installed")
	return nil
}

// Warm loads the configured engines in the worker, downloading model weights
// on the first run.
func (a *App) Warm(ctx context.Context) (*worker.WarmResult, error) {
	settings := a.Settings()
	if !settings.NeedsWorker() {
		a.mu.Lock()
		a.warmError = "no worker is needed for the current settings"
		a.mu.Unlock()
		return nil, nil
	}
	if !engine.DependenciesInstalled(settings) {
		return nil, errors.New("the worker packages are not installed yet")
	}
	if err := a.stage(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	pool := a.pool
	a.mu.Unlock()
	if pool == nil {
		return nil, errors.New("no worker pool is available")
	}
	engines := settings.Engines()
	result, err := pool.Warm(ctx, engines)
	a.mu.Lock()
	a.warmAt = time.Now()
	a.warmResult = result
	if err != nil {
		a.warmError = fmt.Sprintf("%v", err)
	} else {
		a.warmError = warmFailures(result)
	}
	a.mu.Unlock()
	return result, err
}

func warmFailures(result *worker.WarmResult) string {
	if result == nil {
		return ""
	}
	for name, info := range result.Engines {
		if !info.OK {
			return fmt.Sprintf("%s: %s", name, info.Error)
		}
	}
	return ""
}

// RecordRequest stores one finished request for the status page.
func (a *App) RecordRequest(record Record) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append([]Record{record}, a.records...)
	if len(a.records) > maxRecords {
		a.records = a.records[:maxRecords]
	}
	a.totalRequests++
	a.totalAudioSecs += record.AudioSeconds
	if record.Error != "" {
		a.lastErr = record.Error
	}
}

func (a *App) setInstallNote(note string) {
	a.mu.Lock()
	a.installNote = note
	a.mu.Unlock()
}

// NoteListenError records why the plugin's HTTP listener stopped, so the
// status page and Check Connection can say so instead of leaving the operator
// with a provider that answers nothing.
func (a *App) NoteListenError(err error) {
	a.mu.Lock()
	if err == nil {
		a.listenError = ""
	} else {
		a.listenError = err.Error()
	}
	a.mu.Unlock()
}

// Close stops the workers.
func (a *App) Close() {
	a.mu.Lock()
	pool := a.pool
	a.pool = nil
	a.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
}
