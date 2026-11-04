package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/worker"
)

// CheckStaged answers the host's Check Connection button. It tests the staged,
// unsaved settings in the request, never the running configuration, and
// persists nothing: a failed check is a verdict, not a gRPC error.
func (a *App) CheckStaged(ctx context.Context, entries []*pluginv1.ConfigEntry) (bool, string) {
	settings, err := config.Load(entries)
	if err != nil {
		return false, err.Error()
	}

	// Every line below is a separate operator-facing reason, so the first
	// problem is the one reported.
	if problem := a.checkListener(ctx, settings); problem != "" {
		return false, problem
	}
	if settings.Engine == config.EngineEndpoint {
		if problem := checkEndpoint(ctx, settings); problem != "" {
			return false, problem
		}
	}
	if settings.NeedsWorker() {
		if problem := a.checkWorker(ctx, settings); problem != "" {
			return false, problem
		}
	}
	return true, ""
}

// checkListener verifies the port is free when the address differs from the
// one the plugin is already serving on.
func (a *App) checkListener(_ context.Context, settings config.Settings) string {
	running := a.Settings()
	if settings.ListenHost == running.ListenHost && settings.ListenPort == running.ListenPort {
		return ""
	}
	address := net.JoinHostPort(settings.ListenHost, strconv.Itoa(settings.ListenPort))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Sprintf("The plugin cannot listen on %s: %v. Pick another port.", address, err)
	}
	_ = listener.Close()
	return ""
}

// checkEndpoint proves the configured transcription server answers a model
// listing, which is the cheapest call every OpenAI-compatible server has.
func checkEndpoint(ctx context.Context, settings config.Settings) string {
	if strings.TrimSpace(settings.ASREndpoint) == "" {
		return "Set the base URL of your local transcription server, for example http://127.0.0.1:8000/v1."
	}
	if strings.TrimSpace(settings.ASREndpointModel) == "" {
		return "Set the model name your transcription server expects, for example whisper-1."
	}
	modelsURL, err := url.JoinPath(settings.ASREndpoint, "models")
	if err != nil {
		return fmt.Sprintf("The transcription endpoint URL is invalid: %v.", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return fmt.Sprintf("The transcription endpoint URL is invalid: %v.", err)
	}
	if settings.ASREndpointAPIKey != "" {
		request.Header.Set("Authorization", "Bearer "+settings.ASREndpointAPIKey)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Sprintf("The transcription endpoint at %s did not answer: %v.", settings.ASREndpoint, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Sprintf("The transcription endpoint answered HTTP %d for %s: %s", response.StatusCode, modelsURL, strings.TrimSpace(string(body)))
	}
	if names := modelIDs(body); len(names) > 0 && !containsString(names, settings.ASREndpointModel) {
		return fmt.Sprintf("The endpoint at %s offers %s, not %q. Set asr_endpoint_model to one of those, or leave the field as your server expects it.",
			settings.ASREndpoint, strings.Join(names, ", "), settings.ASREndpointModel)
	}
	return ""
}

func modelIDs(body []byte) []string {
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	names := make([]string, 0, len(payload.Data))
	for _, model := range payload.Data {
		if strings.TrimSpace(model.ID) != "" {
			names = append(names, model.ID)
		}
	}
	return names
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// checkWorker proves node is present, the packages are installed, and the
// worker starts and answers a ping under the staged settings.
func (a *App) checkWorker(ctx context.Context, settings config.Settings) string {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version, err := engine.NodeVersion(probeCtx, settings.NodePath)
	if err != nil {
		return fmt.Sprintf("Engine %q needs node on the Silo host: %v. Set node_path if node lives somewhere other than PATH.", settings.Engine, err)
	}
	if !engine.NodeSatisfies(version) {
		return fmt.Sprintf("Node %d or newer is required; %s reports %s.", engine.MinNodeMajor, settings.NodePath, version)
	}
	if !engine.DependenciesInstalled(settings) {
		if settings.AutoProvision {
			// The plugin installs them when this configuration is saved; the
			// status page shows the progress.
			return ""
		}
		return "The worker packages are not installed. Enable auto-provision to install them on save, or run the “Warm models” task in Silo's Tasks page first."
	}

	probe := worker.New(worker.Options{
		NodePath:     settings.NodePath,
		ScriptPath:   settings.ScriptPath(),
		Dir:          settings.WorkerDir(),
		ModelDir:     settings.CacheDir(),
		Engines:      settings.Engines(),
		AppID:        settings.AppID,
		NodeOptions:  []string{"--max-old-space-size=4096"},
		Log:          a.log(),
		ReadyTimeout: 30 * time.Second,
	})
	// The worker's own ping is the honest test: it loads no model but proves
	// the script, node, and every imported package resolve.
	startCtx, cancelStart := context.WithTimeout(ctx, 45*time.Second)
	defer cancelStart()
	if err := probe.Start(startCtx); err != nil {
		return fmt.Sprintf("The Node worker did not start: %v", err)
	}
	defer probe.Stop()
	return ""
}
