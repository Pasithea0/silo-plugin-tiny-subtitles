// Package asr talks to an OpenAI-compatible transcription endpoint:
// the local Whisper server some operators already run beside Silo (speaches,
// whisper.cpp's server, wyoming-whisper's HTTP shim, ...).
//
// The request mirrors what Silo's own client sends, so a server that works for
// Silo works here: multipart audio, response_format=verbose_json, both
// timestamp granularities, and the faster-whisper vad_filter extension that
// self-hosted servers need for honest segment times.
package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// DefaultTimeout bounds one request to the configured endpoint.
const DefaultTimeout = 20 * time.Minute

// Word is one recognized word with its timing.
type Word struct {
	Text  string
	Start float64
	End   float64
}

// Segment is one timed segment as the endpoint reported it.
type Segment struct {
	Start float64
	End   float64
	Text  string
	Words []Word
}

// Result is one transcription.
type Result struct {
	Text            string
	Language        string
	DurationSeconds float64
	Segments        []Segment
	Words           []Word
}

// Endpoint is a client for one OpenAI-compatible transcription server.
type Endpoint struct {
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
	HTTP    *http.Client
}

// Configured reports whether the endpoint has enough settings to be called.
func (e *Endpoint) Configured() bool {
	return strings.TrimSpace(e.BaseURL) != "" && strings.TrimSpace(e.Model) != ""
}

// Transcribe posts one audio file and parses the verbose_json reply.
func (e *Endpoint) Transcribe(ctx context.Context, audioPath, language string) (*Result, error) {
	if !e.Configured() {
		return nil, fmt.Errorf("no transcription endpoint is configured")
	}
	audio, err := os.Open(audioPath)
	if err != nil {
		return nil, fmt.Errorf("open audio %q: %w", audioPath, err)
	}
	defer audio.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", path.Base(audioPath))
	if err != nil {
		return nil, fmt.Errorf("build upload: %w", err)
	}
	if _, err := io.Copy(part, audio); err != nil {
		return nil, fmt.Errorf("build upload: %w", err)
	}
	fields := [][2]string{
		{"model", e.Model},
		{"response_format", "verbose_json"},
	}
	if language != "" {
		fields = append(fields, [2]string{"language", language})
	}
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return nil, fmt.Errorf("build upload: %w", err)
		}
	}
	// Both granularities, plus the faster-whisper extension: without
	// vad_filter a self-hosted Whisper stretches segment times across
	// silence, which is exactly what Align then cannot fix.
	for _, granularity := range []string{"segment", "word"} {
		if err := writer.WriteField("timestamp_granularities[]", granularity); err != nil {
			return nil, fmt.Errorf("build upload: %w", err)
		}
	}
	if err := writer.WriteField("vad_filter", "true"); err != nil {
		return nil, fmt.Errorf("build upload: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("build upload: %w", err)
	}

	requestURL, err := endpointURL(e.BaseURL, "audio/transcriptions")
	if err != nil {
		return nil, err
	}
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, &body)
	if err != nil {
		return nil, fmt.Errorf("build transcription request: %w", err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	if e.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+e.APIKey)
	}

	client := e.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("call transcription endpoint: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	payload, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read transcription response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fmt.Errorf("transcription endpoint answered %d: %s", response.StatusCode, snippet(payload))
	}
	return parseVerboseJSON(payload)
}

func endpointURL(baseURL, suffix string) (string, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", fmt.Errorf("transcription endpoint URL is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse transcription endpoint URL: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("transcription endpoint URL %q is not absolute", baseURL)
	}
	// Keep whatever path the operator gave: many servers mount /v1, some do
	// not, and the OpenAI client convention is to append the operation path.
	joined, err := url.JoinPath(parsed.String(), suffix)
	if err != nil {
		return "", fmt.Errorf("build transcription endpoint URL: %w", err)
	}
	return joined, nil
}

// wire format, matching OpenAI's verbose_json and the faster-whisper servers
// that nest word timings inside each segment.
type wireResponse struct {
	Task     string   `json:"task"`
	Language string   `json:"language"`
	Text     string   `json:"text"`
	Duration *float64 `json:"duration"`
	Segments *[]struct {
		Start *float64 `json:"start"`
		End   *float64 `json:"end"`
		Text  string   `json:"text"`
		Words []struct {
			Word  string   `json:"word"`
			Start *float64 `json:"start"`
			End   *float64 `json:"end"`
		} `json:"words"`
	} `json:"segments"`
	Words []struct {
		Word  string   `json:"word"`
		Start *float64 `json:"start"`
		End   *float64 `json:"end"`
	} `json:"words"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func parseVerboseJSON(payload []byte) (*Result, error) {
	var decoded wireResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, fmt.Errorf("transcription endpoint did not answer JSON: %s", snippet(payload))
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return nil, fmt.Errorf("transcription endpoint failed: %s", decoded.Error.Message)
	}
	if decoded.Segments == nil {
		return nil, fmt.Errorf("transcription endpoint ignored verbose_json: no segments in the response")
	}

	result := &Result{
		Text:     strings.TrimSpace(decoded.Text),
		Language: strings.TrimSpace(decoded.Language),
	}
	if decoded.Duration != nil {
		result.DurationSeconds = *decoded.Duration
	}
	for _, segment := range *decoded.Segments {
		if segment.Start == nil || segment.End == nil {
			continue
		}
		parsed := Segment{
			Start: *segment.Start,
			End:   *segment.End,
			Text:  strings.TrimSpace(segment.Text),
		}
		for _, word := range segment.Words {
			if word.Start == nil || word.End == nil {
				continue
			}
			parsed.Words = append(parsed.Words, Word{Text: strings.TrimSpace(word.Word), Start: *word.Start, End: *word.End})
		}
		if parsed.Text == "" && len(parsed.Words) == 0 {
			continue
		}
		result.Segments = append(result.Segments, parsed)
		result.Words = append(result.Words, parsed.Words...)
	}
	for _, word := range decoded.Words {
		if word.Start == nil || word.End == nil {
			continue
		}
		result.Words = append(result.Words, Word{Text: strings.TrimSpace(word.Word), Start: *word.Start, End: *word.End})
	}
	if result.DurationSeconds == 0 && len(result.Segments) > 0 {
		result.DurationSeconds = result.Segments[len(result.Segments)-1].End
	}
	// A response with content but no usable timing cannot become subtitles,
	// and Silo would fail the chunk anyway: say so here, where the message can
	// name the endpoint.
	if len(result.Segments) == 0 && len(result.Words) == 0 {
		if len(*decoded.Segments) > 0 {
			return nil, fmt.Errorf("transcription endpoint returned segments without usable timestamps")
		}
		if result.Text != "" {
			return nil, fmt.Errorf("transcription endpoint returned text without timed segments")
		}
	}
	return result, nil
}

func snippet(payload []byte) string {
	text := strings.TrimSpace(string(payload))
	if len(text) > 400 {
		text = text[:400] + "..."
	}
	if text == "" {
		return "(empty body)"
	}
	return strconv.Quote(text)
}
