package asr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// audio writes a small file to stand in for a chunk of audio.
func audio(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chunk00001.wav")
	if err := os.WriteFile(path, []byte("RIFF....WAVEfmt "), 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	return path
}

// TestTranscribeSendsSiloShapedRequest pins the request Silo's own client
// sends, including the faster-whisper vad_filter extension that self-hosted
// servers need for honest segment times.
func TestTranscribeSendsSiloShapedRequest(t *testing.T) {
	var (
		gotModel     string
		gotFormat    string
		gotLanguage  string
		gotVAD       string
		gotGranular  []string
		gotFilename  string
		gotPath      string
		gotAuthoriz  string
		responseBody = `{
		  "task":"transcribe","language":"english","duration":11.0,"text":"And so my",
		  "segments":[{"id":0,"start":0.0,"end":2.11,"text":"And so","words":[
		     {"word":"And","start":0.24,"end":0.52},{"word":"so","start":0.56,"end":1.04}]},
		    {"id":1,"start":3.3,"end":4.3,"text":"my","words":[{"word":"my","start":3.3,"end":3.6}]}]
		}`
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuthoriz = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse upload: %v", err)
		}
		gotModel = r.FormValue("model")
		gotFormat = r.FormValue("response_format")
		gotLanguage = r.FormValue("language")
		gotVAD = r.FormValue("vad_filter")
		gotGranular = r.MultipartForm.Value["timestamp_granularities[]"]
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("read upload: %v", err)
		} else {
			defer file.Close()
			gotFilename = header.Filename
			_, _ = io.ReadAll(file)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	defer server.Close()

	endpoint := &Endpoint{BaseURL: server.URL + "/v1/", Model: "whisper-1", APIKey: "secret"}
	result, err := endpoint.Transcribe(context.Background(), audio(t), "en")
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}

	if gotPath != "/v1/audio/transcriptions" {
		t.Errorf("path = %q, want the OpenAI operation path appended to the base URL", gotPath)
	}
	if gotModel != "whisper-1" || gotFormat != "verbose_json" || gotLanguage != "en" {
		t.Errorf("fields = model %q, format %q, language %q", gotModel, gotFormat, gotLanguage)
	}
	if gotVAD != "true" {
		t.Error("vad_filter must be sent, or self-hosted Whisper stretches segment times across silence")
	}
	if len(gotGranular) != 2 {
		t.Errorf("timestamp_granularities = %v, want segment and word", gotGranular)
	}
	if gotFilename != "chunk00001.wav" {
		t.Errorf("filename = %q", gotFilename)
	}
	if gotAuthoriz != "Bearer secret" {
		t.Errorf("authorization = %q", gotAuthoriz)
	}

	if result.Text != "And so my" || result.Language != "english" {
		t.Errorf("result = %+v", result)
	}
	if result.DurationSeconds != 11 {
		t.Errorf("duration = %v", result.DurationSeconds)
	}
	if len(result.Words) != 3 {
		t.Fatalf("words = %+v, want the three nested word timings", result.Words)
	}
	if result.Words[1].Text != "so" || result.Words[1].Start != 0.56 {
		t.Errorf("second word = %+v", result.Words[1])
	}
	if len(result.Segments) != 2 {
		t.Errorf("segments = %+v", result.Segments)
	}
}

// TestTranscribeReadsTopLevelWords covers servers that follow OpenAI and put
// the word timings beside the segments.
func TestTranscribeReadsTopLevelWords(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"language":"en","duration":2.5,
		  "segments":[{"start":0,"end":2.5,"text":"Hello there"}],
		  "words":[{"word":"Hello","start":0,"end":0.5},{"word":"there","start":0.5,"end":1.0}]}`))
	}))
	defer server.Close()

	endpoint := &Endpoint{BaseURL: server.URL, Model: "whisper-1"}
	result, err := endpoint.Transcribe(context.Background(), audio(t), "")
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if len(result.Words) != 2 || result.Words[0].Text != "Hello" {
		t.Errorf("words = %+v", result.Words)
	}
}

func TestTranscribeRejectsUnusableResponses(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"ignored verbose_json": {200, `{"language":"en","text":"hello"}`, "ignored verbose_json"},
		"not json":             {200, "<html>nope</html>", "did not answer JSON"},
		"http error":           {500, `{"error":{"message":"model not found"}}`, "answered 500"},
		"missing timestamps":   {200, `{"segments":[{"text":"hello"}]}`, "without usable timestamps"},
		"text without cues":    {200, `{"text":"hello there"}`, "ignored verbose_json"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(testCase.status)
				_, _ = w.Write([]byte(testCase.body))
			}))
			defer server.Close()

			endpoint := &Endpoint{BaseURL: server.URL, Model: "whisper-1"}
			_, err := endpoint.Transcribe(context.Background(), audio(t), "")
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("error = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

// TestTranscribeSurfacesProviderErrors keeps a provider's own message: it is
// what tells an operator that the model name is wrong.
func TestTranscribeSurfacesProviderErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		payload, _ := json.Marshal(map[string]any{"error": map[string]string{"message": "unknown model"}})
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	endpoint := &Endpoint{BaseURL: server.URL, Model: "nope"}
	_, err := endpoint.Transcribe(context.Background(), audio(t), "")
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("error = %v, want the provider's message", err)
	}
}

func TestEndpointURL(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{"http://127.0.0.1:8000/v1", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://127.0.0.1:8000/v1/", "http://127.0.0.1:8000/v1/audio/transcriptions"},
		{"http://speaches.local:9000", "http://speaches.local:9000/audio/transcriptions"},
	}
	for _, testCase := range cases {
		got, err := endpointURL(testCase.base, "audio/transcriptions")
		if err != nil {
			t.Errorf("endpointURL(%q): %v", testCase.base, err)
			continue
		}
		if got != testCase.want {
			t.Errorf("endpointURL(%q) = %q, want %q", testCase.base, got, testCase.want)
		}
	}
	for _, bad := range []string{"", "127.0.0.1:8000", "://nope"} {
		if _, err := endpointURL(bad, "audio/transcriptions"); err == nil {
			t.Errorf("endpointURL(%q) should have failed", bad)
		}
	}
}

func TestConfigured(t *testing.T) {
	if (&Endpoint{BaseURL: "http://x"}).Configured() {
		t.Error("a URL without a model is not configured")
	}
	if (&Endpoint{Model: "whisper-1"}).Configured() {
		t.Error("a model without a URL is not configured")
	}
	if !(&Endpoint{BaseURL: "http://x", Model: "whisper-1"}).Configured() {
		t.Error("a URL and a model are configured")
	}
}
