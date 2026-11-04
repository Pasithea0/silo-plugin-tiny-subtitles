// Command silo-plugin-tiny-subtitles is a Silo plugin that generates subtitles
// on the server that hosts Silo.
//
// It answers Silo's own AI subtitle pipeline as an OpenAI-compatible
// transcription endpoint, transcribing audio with Desert Ant Voz (or with a
// local Whisper server the operator already runs) and then tightening every
// word's start and end with Desert Ant Align. Silo keeps doing the rest:
// chunking the audio, building cues, storing the track, and streaming it to
// players, including session-attached live jobs while something is playing.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/app"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/server"
)

// version is stamped in by the release build ("dev" outside a stamped build,
// in which case the manifest's own version is kept).
var version = "dev"

// taskWarm is the capability id of the one scheduled task: install the
// worker's packages and load the models.
const taskWarm = "warm"

//go:embed manifest.json
var manifestJSON []byte

func main() {
	// The host runs `plugin manifest` to read this plugin's manifest before
	// installing it, so that path must have no side effects: no listener, no
	// package installation.
	if len(os.Args) > 1 && os.Args[1] == "manifest" {
		if err := printManifest(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	reconfigured := make(chan struct{}, 1)
	application := app.New(app.Options{
		Version:      version,
		Log:          logger,
		Reconfigured: reconfigured,
	})
	srv := &server.Server{App: application, Log: logger}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer application.Close()

	go supervise(ctx, application, srv, reconfigured, logger)

	// ServeManifestWithOptions loads the embedded manifest itself, stamps it
	// with the build version and the running binary's checksum, and serves it
	// with the capability servers below.
	runtime.ServeManifestWithOptions(manifestJSON, buildVersion(version), runtime.CapabilityServers{
		HttpRoutes:    &httpRoutesServer{server: srv},
		ScheduledTask: &scheduledTaskServer{application: application, log: logger},
	},
		runtime.WithConfigure(application.Configure),
		runtime.WithConfigurationChecks(&configurationChecksServer{application: application}),
	)
}

// buildVersion keeps the manifest's own version when the binary carries no
// release stamp.
func buildVersion(stamped string) string {
	if stamped == "dev" {
		return ""
	}
	return stamped
}

// printManifest writes the manifest the host reads at install time, with the
// running binary's checksum, in the snake_case the packaged manifest.json uses.
func printManifest() error {
	manifest, err := publicmanifest.LoadWithChecksum(manifestJSON, buildVersion(version))
	if err != nil {
		return fmt.Errorf("load embedded manifest: %w", err)
	}
	encoded, err := (protojson.MarshalOptions{Indent: "  ", UseProtoNames: true}).Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	fmt.Println(string(encoded))
	return nil
}

// supervise keeps the plugin's own HTTP listener bound to the configured
// address: the plugin serves the transcription endpoint itself, because Silo's
// AI provider client calls an absolute base URL.
func supervise(
	ctx context.Context,
	application *app.App,
	srv *server.Server,
	reconfigured <-chan struct{},
	logger *slog.Logger,
) {
	var (
		stopListen context.CancelFunc
		address    string
	)
	bind := func() {
		settings := application.Settings()
		wanted := net.JoinHostPort(settings.ListenHost, strconv.Itoa(settings.ListenPort))
		if wanted == address && stopListen != nil {
			return
		}
		if stopListen != nil {
			stopListen()
			stopListen = nil
		}
		if !settings.NeedsWorker() && settings.Engine != config.EngineEndpoint {
			logger.Warn("nothing to serve: check the engine settings")
		}
		listenCtx, cancel := context.WithCancel(ctx)
		stopListen = cancel
		address = wanted
		go func() {
			if err := srv.Listen(listenCtx, settings); err != nil {
				logger.Error("the transcription endpoint stopped", "error", err)
				application.NoteListenError(err)
			}
		}()
	}

	bind()
	application.Start(ctx)
	for {
		select {
		case <-ctx.Done():
			if stopListen != nil {
				stopListen()
			}
			return
		case <-reconfigured:
			bind()
			application.Start(ctx)
		}
	}
}

// httpRoutesServer answers the host's HTTP route proxy. The plugin's status
// page is reachable at Silo's own plugin route URL as well as on the plugin's
// listener, so an operator inside Silo can see what the engine is doing.
type httpRoutesServer struct {
	pluginv1.UnimplementedHttpRoutesServer
	server *server.Server
}

func (h *httpRoutesServer) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	target := "http://plugin.invalid" + req.GetPath()
	if query := req.GetQuery(); query != nil {
		values := url.Values{}
		for key, value := range query.AsMap() {
			switch typed := value.(type) {
			case string:
				values.Set(key, typed)
			case []any:
				for _, item := range typed {
					values.Add(key, fmt.Sprintf("%v", item))
				}
			default:
				values.Set(key, fmt.Sprintf("%v", typed))
			}
		}
		if encoded := values.Encode(); encoded != "" {
			target += "?" + encoded
		}
	}
	request, err := http.NewRequestWithContext(ctx, req.GetMethod(), target, strings.NewReader(string(req.GetBody())))
	if err != nil {
		return nil, fmt.Errorf("build plugin route request: %w", err)
	}
	for key, value := range req.GetHeaders() {
		request.Header.Set(key, value)
	}

	recorder := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(recorder, request)

	headers := map[string]string{}
	for key, values := range recorder.Header() {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}
	return &pluginv1.HandleHTTPResponse{
		StatusCode: int32(recorder.Code),
		Headers:    headers,
		Body:       recorder.Body.Bytes(),
	}, nil
}

// scheduledTaskServer runs the plugin's tasks. The host keys a task by
// installation and capability, so only the capability suffix matters here.
type scheduledTaskServer struct {
	pluginv1.UnimplementedScheduledTaskServer
	application *app.App
	log         *slog.Logger
}

func (s *scheduledTaskServer) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	key := req.GetTaskKey()
	if !strings.HasSuffix(key, taskWarm) {
		return nil, fmt.Errorf("unknown task %q", key)
	}

	settings := s.application.Settings()
	output := map[string]any{
		"engine":    settings.Engine,
		"model_dir": settings.ModelDir,
		"data_dir":  settings.DataDir,
	}
	if settings.NeedsWorker() {
		if err := s.application.Install(ctx); err != nil {
			return nil, fmt.Errorf("install worker packages: %w", err)
		}
		packages := engine.Packages(settings)
		installed := map[string]any{}
		for name, wanted := range packages {
			installed[name] = wanted
		}
		output["packages"] = installed
	}
	warm, err := s.application.Warm(ctx)
	if err != nil {
		return nil, fmt.Errorf("warm models: %w", err)
	}
	if warm != nil {
		engines := map[string]any{}
		for name, info := range warm.Engines {
			engines[name] = map[string]any{
				"ok":             info.OK,
				"loaded_seconds": info.LoadedInSeconds,
				"sdk_version":    info.SDKVersion,
				"error":          info.Error,
			}
		}
		output["engines"] = engines
	}
	s.log.Info("warm task finished", "task_key", key)

	encoded, err := structpb.NewStruct(output)
	if err != nil {
		return nil, fmt.Errorf("encode task output: %w", err)
	}
	return &pluginv1.RunScheduledTaskResponse{Output: encoded}, nil
}

// configurationChecksServer answers Check Connection with the plugin's own
// verdict on staged settings.
type configurationChecksServer struct {
	pluginv1.UnimplementedConfigurationChecksServer
	application *app.App
}

func (c *configurationChecksServer) TestConfiguration(ctx context.Context, req *pluginv1.TestConfigurationRequest) (*pluginv1.TestConfigurationResponse, error) {
	ok, message := c.application.CheckStaged(ctx, req.GetConfig())
	return &pluginv1.TestConfigurationResponse{Ok: ok, Message: message}, nil
}
