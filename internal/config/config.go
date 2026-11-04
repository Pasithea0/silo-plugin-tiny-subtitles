// Package config reads the plugin's settings from the Runtime.Configure
// entries the Silo host sends, and fills in the defaults a fresh install
// starts from.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// SchemaKey is the manifest global config schema key this plugin writes its
// settings under.
const SchemaKey = "settings"

// Engines the plugin can transcribe with.
const (
	// EngineVoz runs Desert Ant Voz on this machine through the Node worker.
	EngineVoz = "voz"
	// EngineEndpoint sends audio to an OpenAI-compatible transcription
	// endpoint the operator already runs (speaches, whisper.cpp's server, ...).
	EngineEndpoint = "endpoint"
)

// Settings is the plugin's configuration. Zero values mean "not configured":
// Load applies the defaults below, so a fresh install runs with Voz and the
// bundled worker.
type Settings struct {
	// Engine selects the speech recognizer: "voz" or "endpoint".
	Engine string
	// ASREndpoint is the base URL of an OpenAI-compatible transcription
	// endpoint, used when Engine is "endpoint".
	ASREndpoint string
	// ASREndpointModel is the model field sent to that endpoint.
	ASREndpointModel string
	// ASREndpointAPIKey is an optional bearer token for that endpoint.
	ASREndpointAPIKey string
	// NodePath is the node executable the worker runs under.
	NodePath string
	// NpmPath is the npm executable used to install the worker's packages.
	NpmPath string
	// DataDir holds the worker, its node_modules, and downloaded models.
	DataDir string
	// ModelDir holds downloaded model weights (Align, Voz).
	ModelDir string
	// Refine tightens the recognizer's word timings with Desert Ant Align.
	Refine bool
	// ListenHost and ListenPort are the address the OpenAI-compatible
	// endpoint binds.
	ListenHost string
	ListenPort int
	// ModelName is the model id the plugin advertises and accepts. Silo sends
	// it as the `model` field; the plugin ignores its value.
	ModelName string
	// APIToken, when set, is required as a bearer token by every endpoint.
	APIToken string
	// MaxAudioSeconds rejects oversized uploads before they are processed.
	MaxAudioSeconds int
	// RequestTimeoutSeconds bounds one transcription request.
	RequestTimeoutSeconds int
	// WorkerConcurrency is how many Node workers run audio at once.
	WorkerConcurrency int
	// AutoProvision installs the worker's Node packages at startup when they
	// are missing.
	AutoProvision bool
	// KeepWarm loads the models at startup instead of on the first request.
	KeepWarm bool
	// LicenseEndpoint overrides the Desert Ant license endpoint (DAL_LICENSE_ENDPOINT).
	LicenseEndpoint string
	// AppID names this deployment in Desert Ant's license requests.
	AppID string
}

// Defaults returns the settings a fresh install runs with. It is the raw
// table: Load applies it and then resolves the paths that depend on where the
// plugin was installed.
func Defaults() Settings {
	return Settings{
		Engine:                EngineVoz,
		ASREndpointModel:      "whisper-1",
		NodePath:              "node",
		NpmPath:               "npm",
		ListenHost:            "127.0.0.1",
		ListenPort:            8899,
		ModelName:             "on-device-align",
		MaxAudioSeconds:       900,
		RequestTimeoutSeconds: 1200,
		WorkerConcurrency:     1,
		Refine:                true,
		AutoProvision:         true,
		KeepWarm:              true,
		AppID:                 "silo-on-device-subtitles",
	}
}

// Load reads the host's Configure entries over the defaults and validates the
// result. A missing or malformed entry is reported so the operator sees it in
// Check Connection rather than at the first transcription.
func Load(entries []*pluginv1.ConfigEntry) (Settings, error) {
	settings := Defaults()
	raw := map[string]any{}
	for _, entry := range entries {
		if entry == nil || entry.GetKey() != SchemaKey || entry.GetValue() == nil {
			continue
		}
		raw = entry.GetValue().AsMap()
	}

	var problems []string
	pick := func(key string) (any, bool) {
		value, ok := raw[key]
		return value, ok
	}
	str := func(key string, target *string) {
		value, ok := pick(key)
		if !ok || value == nil {
			return
		}
		text, ok := value.(string)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s must be a string", key))
			return
		}
		*target = strings.TrimSpace(text)
	}
	boolean := func(key string, target *bool) {
		value, ok := pick(key)
		if !ok || value == nil {
			return
		}
		flag, ok := value.(bool)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s must be a boolean", key))
			return
		}
		*target = flag
	}
	number := func(key string, target *int) {
		value, ok := pick(key)
		if !ok || value == nil {
			return
		}
		float, ok := value.(float64)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s must be a number", key))
			return
		}
		*target = int(float)
	}

	str("engine", &settings.Engine)
	str("asr_endpoint", &settings.ASREndpoint)
	str("asr_endpoint_model", &settings.ASREndpointModel)
	str("asr_endpoint_api_key", &settings.ASREndpointAPIKey)
	str("node_path", &settings.NodePath)
	str("npm_path", &settings.NpmPath)
	str("data_dir", &settings.DataDir)
	str("model_dir", &settings.ModelDir)
	str("listen_host", &settings.ListenHost)
	str("model_name", &settings.ModelName)
	str("api_token", &settings.APIToken)
	str("license_endpoint", &settings.LicenseEndpoint)
	str("app_id", &settings.AppID)
	boolean("refine", &settings.Refine)
	boolean("auto_provision", &settings.AutoProvision)
	boolean("keep_warm", &settings.KeepWarm)
	number("listen_port", &settings.ListenPort)
	number("max_audio_seconds", &settings.MaxAudioSeconds)
	number("request_timeout_seconds", &settings.RequestTimeoutSeconds)
	number("worker_concurrency", &settings.WorkerConcurrency)

	if err := settings.normalize(&problems); err != nil {
		return Settings{}, err
	}
	if len(problems) > 0 {
		return Settings{}, fmt.Errorf("plugin settings are invalid: %s", strings.Join(problems, "; "))
	}
	return settings, nil
}

// Resolve returns the settings the plugin runs with before the host has sent
// any: the defaults, with the paths that depend on the install directory
// filled in.
func Resolve() Settings {
	settings, err := Load(nil)
	if err != nil {
		// A path that cannot be resolved leaves the process running with the
		// raw defaults; Check Connection reports what is wrong.
		return Defaults()
	}
	return settings
}

func (s *Settings) normalize(problems *[]string) error {
	s.Engine = strings.ToLower(s.Engine)
	switch s.Engine {
	case "":
		s.Engine = EngineVoz
	case EngineVoz, EngineEndpoint:
	default:
		*problems = append(*problems, fmt.Sprintf("engine must be %q or %q", EngineVoz, EngineEndpoint))
	}
	if s.Engine == EngineEndpoint {
		parsed, err := url.Parse(s.ASREndpoint)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			*problems = append(*problems, "asr_endpoint must be an absolute http(s) URL when engine is endpoint")
		}
	}
	if s.ListenPort < 1 || s.ListenPort > 65535 {
		*problems = append(*problems, "listen_port must be between 1 and 65535")
	}
	if strings.TrimSpace(s.ListenHost) == "" {
		s.ListenHost = "127.0.0.1"
	}
	if s.ModelName == "" {
		s.ModelName = Defaults().ModelName
	}
	if s.MaxAudioSeconds < 1 {
		s.MaxAudioSeconds = Defaults().MaxAudioSeconds
	}
	if s.RequestTimeoutSeconds < 1 {
		s.RequestTimeoutSeconds = Defaults().RequestTimeoutSeconds
	}
	if s.WorkerConcurrency < 1 {
		s.WorkerConcurrency = 1
	}
	if s.WorkerConcurrency > 8 {
		s.WorkerConcurrency = 8
	}
	if s.NodePath == "" {
		s.NodePath = "node"
	}
	if s.NpmPath == "" {
		s.NpmPath = "npm"
	}

	installDir, err := InstallDir()
	if err != nil {
		return err
	}
	if s.DataDir == "" {
		s.DataDir = filepath.Join(installDir, "data")
	}
	s.DataDir = filepath.Clean(s.DataDir)
	if s.ModelDir == "" {
		s.ModelDir = filepath.Join(s.DataDir, "models")
	}
	if s.AppID == "" {
		s.AppID = Defaults().AppID
	}
	return nil
}

// WorkerDir is where the Node worker and its packages live.
func (s Settings) WorkerDir() string { return filepath.Join(s.DataDir, "worker") }

// ScriptPath is the worker entry point inside WorkerDir.
func (s Settings) ScriptPath() string { return filepath.Join(s.WorkerDir(), "worker.mjs") }

// TempDir holds the audio uploads in flight.
func (s Settings) TempDir() string { return filepath.Join(s.DataDir, "tmp") }

// AlignModelDir is where Align's weights are cached.
func (s Settings) AlignModelDir() string { return filepath.Join(s.ModelDir, "align") }

// CacheDir is exported to the worker as XDG_CACHE_HOME, so every model the
// worker downloads lands under the configured model directory.
func (s Settings) CacheDir() string { return s.ModelDir }

// Engines lists the worker engines the current settings need.
func (s Settings) Engines() []string {
	engines := []string{}
	if s.Refine {
		engines = append(engines, "align")
	}
	if s.Engine == EngineVoz {
		engines = append(engines, "voz")
	}
	return engines
}

// NeedsWorker reports whether anything in these settings requires the Node
// worker. An endpoint engine with refinement off is a pure Go proxy.
func (s Settings) NeedsWorker() bool { return len(s.Engines()) > 0 }

// InstallDir is the directory the plugin binary was installed into; the host
// extracts the package's files beside the binary.
func InstallDir() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve plugin executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		resolved = executable
	}
	return filepath.Dir(resolved), nil
}

// PackagedWorkerDir is the worker source shipped inside the plugin package.
func PackagedWorkerDir() (string, error) {
	installDir, err := InstallDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(installDir, "worker"), nil
}
