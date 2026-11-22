package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/asr"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/worker"
)

// stubScript is the shell worker the package tests run instead of node.
func stubScript(t *testing.T) string {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "worker", "testdata", "stub-worker.sh"))
	if err != nil {
		t.Fatalf("resolve stub: %v", err)
	}
	return script
}

func stubPool(t *testing.T) *worker.Pool {
	t.Helper()
	pool := worker.NewPool(worker.Options{
		NodePath:     "/bin/sh",
		ScriptPath:   stubScript(t),
		Dir:          t.TempDir(),
		ModelDir:     t.TempDir(),
		ReadyTimeout: 5 * time.Second,
	}, 1)
	t.Cleanup(pool.Close)
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("start stub pool: %v", err)
	}
	return pool
}

// audioFile writes a small file to stand in for one chunk of audio.
func audioFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chunk00001.wav")
	if err := os.WriteFile(path, []byte("RIFF....WAVEfmt "), 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	return path
}

func vozSettings() config.Settings {
	settings := config.Defaults()
	settings.Engine = config.EngineVoz
	settings.Refine = true
	return settings
}

// TestVozEngineRefinesWords is the core contract: the recognizer's words come
// back with Align's timings and become cues.
func TestVozEngineRefinesWords(t *testing.T) {
	pipe := &Pipeline{Settings: vozSettings(), Workers: stubPool(t)}
	result, err := pipe.Run(context.Background(), Request{AudioPath: "/tmp/chunk.wav"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Engine != config.EngineVoz {
		t.Errorf("engine = %q", result.Engine)
	}
	if result.Text != "And so my" {
		t.Errorf("text = %q", result.Text)
	}
	if !result.AlignRefined || result.AlignError != "" || result.AlignSkipped != "" {
		t.Errorf("refinement state = refined %v, error %q, skipped %q", result.AlignRefined, result.AlignError, result.AlignSkipped)
	}
	if len(result.Words) != 3 || result.Words[0].Start != 0.34 {
		t.Errorf("words = %+v, want the stub's refined starts", result.Words)
	}
	if len(result.Segments) != 1 {
		t.Fatalf("segments = %+v", result.Segments)
	}
	if result.Segments[0].Text != "And so my" {
		t.Errorf("cue text = %q", result.Segments[0].Text)
	}
	if result.Language != "en" {
		t.Errorf("language = %q", result.Language)
	}
}

// TestRefinementOffKeepsRecognizerTimings proves the switch does what it says.
func TestRefinementOffKeepsRecognizerTimings(t *testing.T) {
	settings := vozSettings()
	settings.Refine = false
	pipe := &Pipeline{Settings: settings, Workers: stubPool(t)}
	result, err := pipe.Run(context.Background(), Request{AudioPath: "/tmp/chunk.wav"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Words[0].Start == 0.34 {
		t.Error("the recognizer's own timings should have been kept")
	}
	if result.AlignSkipped != "disabled" {
		t.Errorf("skipped = %q, want disabled", result.AlignSkipped)
	}
}

// TestRefinementFailureStillServesSubtitles proves a broken refiner does not
// cost the user their subtitles.
func TestRefinementFailureStillServesSubtitles(t *testing.T) {
	server := fakeEndpoint(t, `{"language":"en","duration":11,
	  "segments":[{"start":0,"end":1,"text":"Hello","words":[{"word":"Hello","start":0,"end":0.5}]},
	              {"start":1,"end":2,"text":"there","words":[{"word":"there","start":1,"end":1.5}]}]}`)
	defer server.Close()

	broken := worker.NewPool(worker.Options{
		NodePath:     "/nonexistent/node",
		ScriptPath:   "/nonexistent/worker.mjs",
		Dir:          t.TempDir(),
		ModelDir:     t.TempDir(),
		ReadyTimeout: time.Second,
	}, 1)
	t.Cleanup(broken.Close)

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	settings.Refine = true
	pipe := &Pipeline{
		Settings: settings,
		Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"},
		Workers:  broken,
	}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.AlignError == "" {
		t.Error("the failure should be recorded on the result")
	}
	if len(result.Words) != 2 || len(result.Segments) != 1 {
		t.Fatalf("result = %+v, want the recognizer's words and cues built from them", result)
	}
	if result.Words[0].Start != 0 {
		t.Errorf("first word start = %v, want the recognizer's own timing", result.Words[0].Start)
	}
}

// TestUnknownLanguageSkipsRefinement proves an untagged transcript is not fed
// to Align with a guessed language.
func TestUnknownLanguageSkipsRefinement(t *testing.T) {
	server := fakeEndpoint(t, `{"duration":3,"segments":[{"start":0,"end":3,"text":"bonjour",
	  "words":[{"word":"bonjour","start":0,"end":1}]}]}`)
	defer server.Close()

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	settings.Refine = true
	pipe := &Pipeline{
		Settings: settings,
		Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"},
		Workers:  stubPool(t),
	}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.AlignSkipped != "unknown_language" {
		t.Errorf("skipped = %q, want unknown_language", result.AlignSkipped)
	}
}

// TestEndpointEngineWithoutWordsPassesSegmentsThrough covers a Whisper server
// that answers without word granularity: the endpoint's own segments are what
// Silo gets.
func TestEndpointEngineWithoutWordsPassesSegmentsThrough(t *testing.T) {
	server := fakeEndpoint(t, `{"language":"english","duration":6,
	  "segments":[{"start":0,"end":2.5,"text":"First line"},{"start":3,"end":6,"text":"Second line"}]}`)
	defer server.Close()

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	pipe := &Pipeline{Settings: settings, Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"}}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Words) != 0 {
		t.Errorf("words = %+v, want none", result.Words)
	}
	if len(result.Segments) != 2 || result.Segments[1].Text != "Second line" {
		t.Errorf("segments = %+v", result.Segments)
	}
	if result.Language != "en" {
		t.Errorf("language = %q, want the reported name normalized to a code", result.Language)
	}
}

// TestSpeechFreeChunkIsEmptyNotBroken: silence must come back with no cues and
// no text, which is the shape Silo accepts for a speech-free chunk.
func TestSpeechFreeChunkIsEmptyNotBroken(t *testing.T) {
	server := fakeEndpoint(t, `{"duration":30,"segments":[],"text":""}`)
	defer server.Close()

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	pipe := &Pipeline{Settings: settings, Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"}}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Segments) != 0 || result.Text != "" {
		t.Errorf("result = %+v, want nothing", result)
	}
}

// TestChunkBoundaryTimingsAreFittedToTheAudio: an endpoint whose segment starts
// before the chunk or runs past it must not put that span into the result. Align
// does the same thing to word starts, which is what failed whole jobs at a chunk
// boundary.
func TestChunkBoundaryTimingsAreFittedToTheAudio(t *testing.T) {
	server := fakeEndpoint(t, `{"language":"en","duration":30,
	  "segments":[{"start":-0.4,"end":2,"text":"Carried over"},
	              {"start":29.2,"end":31.5,"text":"and on"}]}`)
	defer server.Close()

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	pipe := &Pipeline{Settings: settings, Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"}}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Segments) != 2 {
		t.Fatalf("segments = %+v, want both kept", result.Segments)
	}
	for _, segment := range result.Segments {
		if segment.Start < 0 {
			t.Errorf("segment %+v starts before the audio", segment)
		}
		if segment.End > result.DurationSeconds {
			t.Errorf("segment %+v ends past the audio", segment)
		}
		if segment.End <= segment.Start {
			t.Errorf("segment %+v has no span", segment)
		}
	}
	if result.Segments[0].Start != 0 {
		t.Errorf("first segment starts at %v, want 0", result.Segments[0].Start)
	}
}

func TestReadyReportsMissingPieces(t *testing.T) {
	cases := []struct {
		name     string
		settings config.Settings
		pipe     *Pipeline
		want     string
	}{
		{
			name:     "voz without a worker",
			settings: vozSettings(),
			pipe:     &Pipeline{},
			want:     "node worker",
		},
		{
			name: "endpoint without a URL",
			settings: func() config.Settings {
				settings := config.Defaults()
				settings.Engine = config.EngineEndpoint
				return settings
			}(),
			pipe: &Pipeline{},
			want: "asr_endpoint",
		},
		{
			name:     "unknown engine",
			settings: config.Settings{Engine: "sphinx"},
			pipe:     &Pipeline{},
			want:     "unknown engine",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			testCase.pipe.Settings = testCase.settings
			err := testCase.pipe.Ready()
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

// TestRefinementWithoutAWorkerDegrades proves an endpoint deployment on a host
// without node still produces subtitles, just without the tightened timings.
func TestRefinementWithoutAWorkerDegrades(t *testing.T) {
	server := fakeEndpoint(t, `{"language":"en","duration":3,
	  "segments":[{"start":0,"end":3,"text":"Hello there","words":[{"word":"Hello","start":0,"end":0.5},{"word":"there","start":0.6,"end":1.0}]}]}`)
	defer server.Close()

	settings := config.Defaults()
	settings.Engine = config.EngineEndpoint
	settings.Refine = true
	pipe := &Pipeline{Settings: settings, Endpoint: &asr.Endpoint{BaseURL: server.URL, Model: "whisper-1"}}
	if err := pipe.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	result, err := pipe.Run(context.Background(), Request{AudioPath: audioFile(t)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.AlignSkipped != "worker_unavailable" {
		t.Errorf("skipped = %q, want worker_unavailable", result.AlignSkipped)
	}
	if len(result.Words) != 2 || len(result.Segments) == 0 {
		t.Errorf("result = %+v, want the recognizer's words", result)
	}
}

func TestNormalizeLanguage(t *testing.T) {
	cases := []struct{ reported, hint, want string }{
		{"english", "en", "en"},
		{"", "fr-FR", "fr"},
		{"PT", "", "pt"},
		{"", "", ""},
		{"gibberish", "", "gi"},
	}
	for _, testCase := range cases {
		if got := NormalizeLanguage(testCase.reported, testCase.hint); got != testCase.want {
			t.Errorf("NormalizeLanguage(%q, %q) = %q, want %q", testCase.reported, testCase.hint, got, testCase.want)
		}
	}
}

// fakeEndpoint serves one canned transcription and returns its URL.
func fakeEndpoint(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse upload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}
