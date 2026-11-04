package config

import (
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func entries(t *testing.T, values map[string]any) []*pluginv1.ConfigEntry {
	t.Helper()
	encoded, err := structpb.NewStruct(values)
	if err != nil {
		t.Fatalf("build config entry: %v", err)
	}
	return []*pluginv1.ConfigEntry{{Key: SchemaKey, Value: encoded}}
}

// TestDefaultsResolveUnderTheInstallDir pins the behaviour the plugin relies
// on: with no saved settings, the worker and the models live under the
// directory the plugin was installed into.
func TestDefaultsResolveUnderTheInstallDir(t *testing.T) {
	settings, err := Load(nil)
	if err != nil {
		t.Fatalf("Load(nil): %v", err)
	}
	installDir, err := InstallDir()
	if err != nil {
		t.Fatalf("InstallDir: %v", err)
	}
	if settings.Engine != EngineVoz {
		t.Errorf("engine = %q, want %q", settings.Engine, EngineVoz)
	}
	if want := filepath.Join(installDir, "data"); settings.DataDir != want {
		t.Errorf("data dir = %q, want %q", settings.DataDir, want)
	}
	if want := filepath.Join(installDir, "data", "worker"); settings.WorkerDir() != want {
		t.Errorf("worker dir = %q, want %q", settings.WorkerDir(), want)
	}
	if want := filepath.Join(installDir, "data", "models"); settings.ModelDir != want {
		t.Errorf("model dir = %q, want %q", settings.ModelDir, want)
	}
	if filepath.IsAbs(settings.WorkerDir()) == false {
		t.Error("the worker directory must be absolute, never resolved against the process working directory")
	}
	if !settings.Refine || !settings.NeedsWorker() {
		t.Errorf("defaults should refine with the worker: %+v", settings)
	}
	if got := settings.Engines(); len(got) != 2 || got[0] != "align" || got[1] != "voz" {
		t.Errorf("engines = %v, want align then voz", got)
	}
}

// TestEndpointEngineDropsVoz keeps the endpoint engine from installing the
// recognizer it does not use.
func TestEndpointEngineDropsVoz(t *testing.T) {
	settings, err := Load(entries(t, map[string]any{
		"engine":       EngineEndpoint,
		"asr_endpoint": "http://127.0.0.1:8000/v1",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.NeedsWorker() != true {
		t.Error("refinement still needs the worker")
	}
	engines := settings.Engines()
	if len(engines) != 1 || engines[0] != "align" {
		t.Errorf("engines = %v, want only align", engines)
	}
	settings.Refine = false
	if settings.NeedsWorker() {
		t.Error("an endpoint engine without refinement needs no worker at all")
	}
	if len(settings.Engines()) != 0 {
		t.Errorf("engines = %v, want none", settings.Engines())
	}
}

func TestLoadReadsEveryField(t *testing.T) {
	settings, err := Load(entries(t, map[string]any{
		"engine":                  "endpoint",
		"asr_endpoint":            "http://127.0.0.1:8000/v1",
		"asr_endpoint_model":      "Systran/faster-whisper-large-v3",
		"asr_endpoint_api_key":    "secret",
		"refine":                  false,
		"model_name":              "local-whisper",
		"listen_host":             "0.0.0.0",
		"listen_port":             float64(9000),
		"api_token":               "token",
		"node_path":               "/usr/local/bin/node",
		"npm_path":                "/usr/local/bin/npm",
		"data_dir":                "/var/lib/silo-tiny-subtitles",
		"model_dir":               "/var/lib/silo-tiny-subtitles/models",
		"max_audio_seconds":       float64(600),
		"request_timeout_seconds": float64(300),
		"worker_concurrency":      float64(3),
		"auto_provision":          false,
		"keep_warm":               false,
		"app_id":                  "custom-app",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.Engine != EngineEndpoint || settings.ASREndpoint != "http://127.0.0.1:8000/v1" {
		t.Errorf("engine settings = %+v", settings)
	}
	if settings.ASREndpointModel != "Systran/faster-whisper-large-v3" || settings.ASREndpointAPIKey != "secret" {
		t.Errorf("endpoint model settings = %+v", settings)
	}
	if settings.Refine || settings.ModelName != "local-whisper" {
		t.Errorf("refine/model name = %+v", settings)
	}
	if settings.ListenHost != "0.0.0.0" || settings.ListenPort != 9000 || settings.APIToken != "token" {
		t.Errorf("listener settings = %+v", settings)
	}
	if settings.DataDir != "/var/lib/silo-tiny-subtitles" || settings.ModelDir != "/var/lib/silo-tiny-subtitles/models" {
		t.Errorf("paths = %+v", settings)
	}
	if settings.MaxAudioSeconds != 600 || settings.RequestTimeoutSeconds != 300 || settings.WorkerConcurrency != 3 {
		t.Errorf("limits = %+v", settings)
	}
	if settings.AutoProvision || settings.KeepWarm {
		t.Errorf("switches = %+v", settings)
	}
	if settings.AppID != "custom-app" {
		t.Errorf("app id = %q", settings.AppID)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]map[string]any{
		"unknown engine":       {"engine": "sphinx"},
		"endpoint without URL": {"engine": "endpoint"},
		"relative endpoint":    {"engine": "endpoint", "asr_endpoint": "127.0.0.1:8000"},
		"port out of range":    {"listen_port": float64(70000)},
		"port not a number":    {"listen_port": "8899"},
		"refine not a boolean": {"refine": "yes"},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(entries(t, values)); err == nil {
				t.Fatalf("Load accepted %v", values)
			} else if !strings.Contains(err.Error(), "settings are invalid") {
				t.Fatalf("error = %v, want a settings verdict", err)
			}
		})
	}
}

// TestLoadClampsExoticNumbers keeps a wild value from taking the process down.
func TestLoadClampsExoticNumbers(t *testing.T) {
	settings, err := Load(entries(t, map[string]any{
		"worker_concurrency":      float64(99),
		"max_audio_seconds":       float64(0),
		"request_timeout_seconds": float64(-5),
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.WorkerConcurrency != 8 {
		t.Errorf("worker concurrency = %d, want the 8 ceiling", settings.WorkerConcurrency)
	}
	if settings.MaxAudioSeconds != Defaults().MaxAudioSeconds {
		t.Errorf("max audio = %d, want the default", settings.MaxAudioSeconds)
	}
	if settings.RequestTimeoutSeconds != Defaults().RequestTimeoutSeconds {
		t.Errorf("timeout = %d, want the default", settings.RequestTimeoutSeconds)
	}
}

func TestOtherConfigKeysAreIgnored(t *testing.T) {
	encoded, err := structpb.NewStruct(map[string]any{"theme": "dark"})
	if err != nil {
		t.Fatalf("build entry: %v", err)
	}
	settings, err := Load([]*pluginv1.ConfigEntry{
		{Key: "some-other-plugin-key", Value: encoded},
		nil,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if settings.Engine != EngineVoz {
		t.Errorf("engine = %q, want the defaults", settings.Engine)
	}
}
