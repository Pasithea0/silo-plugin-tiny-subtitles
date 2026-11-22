package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/app"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
)

// newTestServer builds a plugin runtime backed by the shell stub worker, so the
// whole HTTP surface is exercised without node or the Desert Ant packages.
func newTestServer(t *testing.T, extra map[string]any) *Server {
	t.Helper()
	dataDir := t.TempDir()

	stub, err := filepath.Abs(filepath.Join("..", "worker", "testdata", "stub-worker.sh"))
	if err != nil {
		t.Fatalf("resolve stub: %v", err)
	}
	stubBytes, err := os.ReadFile(stub)
	if err != nil {
		t.Fatalf("read stub: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "worker"), 0o755); err != nil {
		t.Fatalf("create worker dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "worker", "worker.mjs"), stubBytes, 0o755); err != nil {
		t.Fatalf("stage stub worker: %v", err)
	}

	// A fake node: it reports a version for --version and otherwise runs the
	// stub, which is what the supervisor does.
	nodePath := filepath.Join(t.TempDir(), "node")
	fakeNode := `#!/bin/sh
if [ "$1" = "--version" ]; then echo v24.1.0; exit 0; fi
# Drop the node flags, then run the worker script through sh.
while [ $# -gt 0 ]; do
  case "$1" in
    --max-old-space-size=*|--input-type=*|-e) shift ;;
    *) break ;;
  esac
done
script="$1"; shift
exec /bin/sh "$script" "$@"
`
	if err := os.WriteFile(nodePath, []byte(fakeNode), 0o755); err != nil {
		t.Fatalf("write fake node: %v", err)
	}

	values := map[string]any{
		"engine":                  config.EngineVoz,
		"node_path":               nodePath,
		"data_dir":                dataDir,
		"model_dir":               filepath.Join(dataDir, "models"),
		"refine":                  true,
		"listen_host":             "127.0.0.1",
		"listen_port":             float64(8899),
		"request_timeout_seconds": float64(30),
	}
	for key, value := range extra {
		values[key] = value
	}
	entries, err := configEntries(values)
	if err != nil {
		t.Fatalf("build config entries: %v", err)
	}

	application := app.New(app.Options{Version: "test", Log: slog.New(slog.DiscardHandler)})
	if err := application.Configure(context.Background(), entries); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	t.Cleanup(application.Close)

	// Stand in for a finished package install: the marker plus the package
	// directories. The pool runs the shell stub, so nothing is really fetched.
	settings := application.Settings()
	for name := range engine.Packages(settings) {
		pkgDir := filepath.Join(settings.WorkerDir(), "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatalf("create package dir: %v", err)
		}
	}
	marker, err := json.Marshal(engine.Deps{
		Engine:      settings.Engine,
		Packages:    engine.Packages(settings),
		InstalledAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("encode deps marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settings.WorkerDir(), engine.DepsFile), marker, 0o644); err != nil {
		t.Fatalf("write deps marker: %v", err)
	}
	return &Server{App: application, Log: slog.New(slog.DiscardHandler)}
}

// configEntries wraps settings the way the host sends them: one entry per
// manifest schema key, with the fields inside a struct.
func configEntries(values map[string]any) ([]*pluginv1.ConfigEntry, error) {
	encoded, err := structpb.NewStruct(values)
	if err != nil {
		return nil, err
	}
	return []*pluginv1.ConfigEntry{{Key: config.SchemaKey, Value: encoded}}, nil
}

// postTranscription sends one multipart transcription request.
func postTranscription(t *testing.T, handler http.Handler, fields map[string]string, body []byte, token string) *httptest.ResponseRecorder {
	t.Helper()
	return postTranscriptionAs(t, handler, "chunk00001.wav", fields, body, token)
}

// postTranscriptionAs is postTranscription with a chosen upload name, which is
// how the stub worker is told which chunk it is answering for.
func postTranscriptionAs(t *testing.T, handler http.Handler, filename string, fields map[string]string, body []byte, token string) *httptest.ResponseRecorder {
	t.Helper()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(body); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &buffer)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestTranscriptionVerboseJSON(t *testing.T) {
	server := newTestServer(t, nil)
	handler := server.Handler()

	recorder := postTranscription(t, handler, map[string]string{
		"model":           "on-device-align",
		"language":        "en",
		"response_format": "verbose_json",
	}, []byte("RIFF....WAVEfmt "), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	var payload struct {
		Task     string  `json:"task"`
		Language string  `json:"language"`
		Duration float64 `json:"duration"`
		Text     string  `json:"text"`
		Segments []struct {
			Start float64 `json:"start"`
			End   float64 `json:"end"`
			Text  string  `json:"text"`
			Words []struct {
				Word  string  `json:"word"`
				Start float64 `json:"start"`
				End   float64 `json:"end"`
			} `json:"words"`
		} `json:"segments"`
		Words []struct {
			Word  string  `json:"word"`
			Start float64 `json:"start"`
		} `json:"words"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v: %s", err, recorder.Body.String())
	}
	if payload.Task != "transcribe" || payload.Language != "en" || payload.Text == "" {
		t.Errorf("payload = %+v", payload)
	}
	if len(payload.Segments) == 0 {
		t.Fatal("Silo needs timed segments; the response had none")
	}
	// Silo reads the field named `word`, both nested and at the top level.
	if len(payload.Segments[0].Words) == 0 || payload.Segments[0].Words[0].Word == "" {
		t.Errorf("nested words = %+v", payload.Segments[0].Words)
	}
	if len(payload.Words) == 0 || payload.Words[0].Word == "" {
		t.Errorf("top-level words = %+v", payload.Words)
	}
	// The stub's refined first word starts at 0.34.
	if payload.Words[0].Start != 0.34 {
		t.Errorf("first word start = %v, want the refined 0.34", payload.Words[0].Start)
	}
	if payload.Segments[0].End < payload.Segments[0].Start {
		t.Error("a segment ended before it started")
	}
}

// TestChunkEdgeWordStartStillAnswers proves the whole path — upload, spool,
// pipeline, cues, verbose_json — cannot produce the response Silo refused in
// the field: a recognizer word whose start Align put slightly before zero. Silo
// treats such a segment as an unusable chunk and fails the whole job without
// retrying, so the endpoint has to fit it to the audio instead.
func TestChunkEdgeWordStartStillAnswers(t *testing.T) {
	server := newTestServer(t, map[string]any{"refine": false})
	recorder := postTranscriptionAs(t, server.Handler(), "edge-chunk00007.wav", map[string]string{
		"model":           "on-device-align",
		"response_format": "verbose_json",
	}, []byte("RIFF....WAVEfmt "), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	var payload any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if reason := siloRejects(t, payload); reason != "" {
		t.Fatalf("Silo would reject the chunk: %s\n%s", reason, recorder.Body.String())
	}
}

func TestResponseFormats(t *testing.T) {
	server := newTestServer(t, nil)
	handler := server.Handler()

	srt := postTranscription(t, handler, map[string]string{"response_format": "srt"}, []byte("RIFF....WAVEfmt "), "")
	if srt.Code != http.StatusOK {
		t.Fatalf("srt status = %d", srt.Code)
	}
	if !strings.Contains(srt.Header().Get("Content-Type"), "subrip") {
		t.Errorf("srt content type = %q", srt.Header().Get("Content-Type"))
	}
	if !strings.Contains(srt.Body.String(), "00:00:00,340 --> 00:00:01,350") {
		t.Errorf("srt body = %q", srt.Body.String())
	}

	vtt := postTranscription(t, handler, map[string]string{"response_format": "vtt"}, []byte("RIFF....WAVEfmt "), "")
	if !strings.HasPrefix(vtt.Body.String(), "WEBVTT") {
		t.Errorf("vtt body = %q", vtt.Body.String())
	}

	plain := postTranscription(t, handler, map[string]string{"response_format": "text"}, []byte("RIFF....WAVEfmt "), "")
	if plain.Body.String() != "And so my" {
		t.Errorf("text body = %q", plain.Body.String())
	}

	bad := postTranscription(t, handler, map[string]string{"response_format": "yaml"}, []byte("RIFF....WAVEfmt "), "")
	if bad.Code != http.StatusBadRequest {
		t.Errorf("unknown format status = %d, want 400", bad.Code)
	}
}

func TestSharedToken(t *testing.T) {
	server := newTestServer(t, map[string]any{"api_token": "hunter2"})
	handler := server.Handler()

	unauthorized := postTranscription(t, handler, nil, []byte("RIFF....WAVEfmt "), "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Errorf("status without a token = %d, want 401", unauthorized.Code)
	}
	wrong := postTranscription(t, handler, nil, []byte("RIFF....WAVEfmt "), "wrong")
	if wrong.Code != http.StatusUnauthorized {
		t.Errorf("status with the wrong token = %d, want 401", wrong.Code)
	}
	authorized := postTranscription(t, handler, nil, []byte("RIFF....WAVEfmt "), "hunter2")
	if authorized.Code != http.StatusOK {
		t.Errorf("status with the token = %d, want 200: %s", authorized.Code, authorized.Body.String())
	}
}

func TestModelsAndHealth(t *testing.T) {
	server := newTestServer(t, map[string]any{"model_name": "library-align"})
	handler := server.Handler()

	models := httptest.NewRecorder()
	handler.ServeHTTP(models, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if models.Code != http.StatusOK || !strings.Contains(models.Body.String(), "library-align") {
		t.Errorf("models = %d %s", models.Code, models.Body.String())
	}

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Errorf("health = %d %s", health.Code, health.Body.String())
	}
	if !strings.Contains(health.Body.String(), `"status":"ok"`) {
		t.Errorf("health = %s", health.Body.String())
	}
}

func TestStatusPage(t *testing.T) {
	server := newTestServer(t, nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/status", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status page = %d", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{"Tiny Subtitles", "127.0.0.1:8899/v1", "Create subtitles from audio"} {
		if !strings.Contains(body, want) {
			t.Errorf("status page is missing %q", want)
		}
	}
	if !strings.Contains(recorder.Header().Get("Content-Type"), "text/html") {
		t.Errorf("content type = %q", recorder.Header().Get("Content-Type"))
	}
}

func TestBadRequests(t *testing.T) {
	server := newTestServer(t, map[string]any{"max_audio_seconds": float64(1)})
	handler := server.Handler()

	// No file field.
	var empty bytes.Buffer
	writer := multipart.NewWriter(&empty)
	_ = writer.WriteField("model", "x")
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &empty)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("status without audio = %d, want 400", recorder.Code)
	}

	// More audio than the settings allow.
	oversized := postTranscription(t, handler, nil, bytes.Repeat([]byte{7}, 4<<20), "")
	if oversized.Code == http.StatusOK {
		t.Errorf("status with oversize audio = %d, want a refusal", oversized.Code)
	}
}

// TestHealthReportsMissingNode proves the endpoint is not reported healthy
// when the recognizer cannot run at all.
func TestHealthReportsMissingNode(t *testing.T) {
	server := newTestServer(t, map[string]any{"node_path": "/nonexistent/node"})
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "node") {
		t.Errorf("health body = %s", recorder.Body.String())
	}
}

// TestEndpointEngineWithoutWorker covers the deployment where the recognizer
// runs elsewhere: no worker, so refinement is skipped and the endpoint's words
// still become cues.
func TestEndpointEngineWithoutWorker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"language":"english","duration":4,
		  "segments":[{"start":0,"end":4,"text":"Hello there",
		     "words":[{"word":"Hello","start":0,"end":0.5},{"word":"there","start":0.6,"end":1.1}]}]}`))
	}))
	defer upstream.Close()

	server := newTestServer(t, map[string]any{
		"engine":             config.EngineEndpoint,
		"asr_endpoint":       upstream.URL,
		"asr_endpoint_model": "whisper-1",
		"refine":             false,
	})
	recorder := postTranscription(t, server.Handler(), map[string]string{"response_format": "verbose_json"}, []byte("RIFF....WAVEfmt "), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		Language string `json:"language"`
		Words    []struct {
			Word string `json:"word"`
		} `json:"words"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Language != "en" {
		t.Errorf("language = %q, want the reported name normalized", payload.Language)
	}
	if len(payload.Words) != 2 {
		t.Errorf("words = %+v", payload.Words)
	}
}
