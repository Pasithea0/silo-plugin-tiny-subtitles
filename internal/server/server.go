// Package server serves the OpenAI-compatible transcription endpoint that
// Silo's AI subtitle pipeline calls, plus a status page for the operator.
//
// The endpoint is deliberately the same shape as the local Whisper servers
// Silo already supports: multipart audio in, verbose_json out. Point a Silo AI
// provider's speech-to-text base URL at http://<host>:<port>/v1 and "Create
// subtitles from audio" runs entirely on this machine.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/app"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/cues"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/pipeline"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/srt"
)

// Server carries the plugin's HTTP surface.
type Server struct {
	App *app.App
	Log *slog.Logger
}

// maxUploadSlack is added to the audio size limit for multipart framing.
const maxUploadSlack = 2 << 20

func (s *Server) app() *app.App { return s.App }

func (s *Server) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// Handler builds the routing table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/audio/transcriptions", s.handleTranscription)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /{$}", s.handleStatus)
	return s.withLogging(s.withAuth(mux))
}

// Listen serves the handler until ctx is cancelled.
func (s *Server) Listen(ctx context.Context, settings config.Settings) error {
	address := net.JoinHostPort(settings.ListenHost, strconv.Itoa(settings.ListenPort))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}
	server := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// A transcription can legitimately run for many minutes; the request
		// timeout is enforced per request by the pipeline instead.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
		BaseContext:  func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	s.log().Info("listening", "address", address)
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve on %s: %w", address, err)
	}
	return nil
}

// withAuth enforces the optional shared token.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := s.app().Settings().APIToken
		if token == "" || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		provided := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
		if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "The API token does not match the plugin's settings.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		s.log().Debug("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", recorder.status,
			"millis", time.Since(started).Milliseconds(),
		)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	report := s.app().Report(context.Background())
	status := http.StatusOK
	if report.Problem != "" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"status":  map[bool]string{true: "ok", false: "degraded"}[status == http.StatusOK],
		"version": s.app().Version(),
		"engine":  report.Settings.Engine,
		"refine":  report.Settings.Refine,
		"problem": report.Problem,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	name := s.app().Settings().ModelName
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{{
			"id":       name,
			"object":   "model",
			"created":  0,
			"owned_by": "silo-plugin-tiny-subtitles",
		}},
	})
}

func (s *Server) handleTranscription(w http.ResponseWriter, r *http.Request) {
	settings := s.app().Settings()
	pipe := s.app().Pipeline()
	if pipe == nil {
		writeError(w, http.StatusServiceUnavailable, "engine_unavailable", "The plugin has no pipeline configured.")
		return
	}

	maxUpload := int64(settings.MaxAudioSeconds)*32000 + maxUploadSlack
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Expected a multipart upload with an audio file: "+err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	upload, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "The upload has no `file` field with audio in it.")
		return
	}
	defer func() { _ = upload.Close() }()

	audioPath, err := s.spool(settings, upload, header)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "storage_error", err.Error())
		return
	}
	defer func() { _ = os.Remove(audioPath) }()

	language := strings.TrimSpace(r.FormValue("language"))
	responseFormat := strings.TrimSpace(r.FormValue("response_format"))
	if responseFormat == "" {
		responseFormat = "json"
	}

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(settings.RequestTimeoutSeconds)*time.Second)
	defer cancel()

	started := time.Now()
	result, err := pipe.Run(ctx, pipeline.Request{AudioPath: audioPath, Language: language})
	total := time.Since(started)
	record := app.Record{
		At:            started,
		Engine:        settings.Engine,
		TotalMillis:   total.Milliseconds(),
		RefineSeconds: 0,
	}
	if result != nil {
		record.AudioSeconds = result.DurationSeconds
		record.EngineSeconds = result.EngineSeconds
		record.RefineSeconds = result.AlignSeconds
		record.Words = len(result.Words)
		record.Cues = len(result.Segments)
	}
	if err != nil {
		record.Error = err.Error()
		s.app().RecordRequest(record)
		s.log().Warn("transcription failed",
			"error", err,
			"audio_seconds", record.AudioSeconds,
			"words", record.Words,
			"millis", total.Milliseconds(),
		)
		writeError(w, http.StatusBadGateway, "transcription_failed", err.Error())
		return
	}
	s.app().RecordRequest(record)
	s.log().Info("transcribed chunk",
		"engine", record.Engine,
		"audio_seconds", record.AudioSeconds,
		"words", record.Words,
		"cues", record.Cues,
		"refine_seconds", record.RefineSeconds,
		"millis", total.Milliseconds(),
	)
	s.writeTranscription(w, result, responseFormat)
}

// spool writes the uploaded audio to the plugin's temp directory, where the
// recognizer and Align both read it.
func (s *Server) spool(settings config.Settings, upload multipart.File, header *multipart.FileHeader) (string, error) {
	if err := os.MkdirAll(settings.TempDir(), 0o755); err != nil {
		return "", fmt.Errorf("create upload directory: %w", err)
	}
	name := filepath.Base(header.Filename)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "chunk.wav"
	}
	path, err := os.CreateTemp(settings.TempDir(), "upload-*-"+name)
	if err != nil {
		return "", fmt.Errorf("create upload file: %w", err)
	}
	if _, err := io.Copy(path, upload); err != nil {
		_ = path.Close()
		_ = os.Remove(path.Name())
		return "", fmt.Errorf("store upload: %w", err)
	}
	if err := path.Close(); err != nil {
		_ = os.Remove(path.Name())
		return "", fmt.Errorf("store upload: %w", err)
	}
	return path.Name(), nil
}

func (s *Server) writeTranscription(w http.ResponseWriter, result *pipeline.Result, format string) {
	switch strings.ToLower(format) {
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, result.Text)
	case "srt":
		w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
		_, _ = io.WriteString(w, srt.FormatSRT(result.Segments))
	case "vtt", "webvtt":
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		_, _ = io.WriteString(w, srt.FormatVTT(result.Segments))
	case "verbose_json":
		payload, repaired := verboseJSON(result)
		if repaired > 0 {
			s.log().Warn("repaired cue timings before answering Silo",
				"segments", len(result.Segments),
				"repaired", repaired,
				"audio_seconds", result.DurationSeconds,
			)
		}
		writeJSON(w, http.StatusOK, payload)
	case "json", "":
		writeJSON(w, http.StatusOK, map[string]any{"text": result.Text, "language": result.Language})
	default:
		writeError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("Unsupported response_format %q. Use verbose_json, json, text, srt or vtt.", format))
	}
}

// shortestCue is how long a repaired cue is made when its own span is unusable.
const shortestCue = 0.05

// verboseJSON renders OpenAI's verbose_json: segments with nested word timings,
// which is what Silo parses. A chunk with no speech returns an empty segment
// array and no text, which Silo accepts as speech-free.
//
// Silo validates every segment it receives and treats one bad span as a failed
// chunk, which fails the whole subtitle job and is not retried: `start < 0` or
// `end <= start` on any cue with text is enough, and a cue that starts before
// the one before it ended is not a track. The repair below makes that impossible
// to emit — a word Align nudged a few milliseconds before zero, a span that
// ended where it started, or a cue that overtook its neighbour is fitted to the
// audio instead of failing the job. It reports how many spans it had to move so
// the operator can see it in the log.
func verboseJSON(result *pipeline.Result) (map[string]any, int) {
	repaired := 0
	segments := make([]map[string]any, 0, len(result.Segments))
	// Cues are emitted in order, each starting no earlier than the previous
	// one ended: a cue that overtakes its neighbour would put two subtitles
	// on screen at once, out of order.
	previousEnd := 0.0
	for _, segment := range result.Segments {
		text := strings.TrimSpace(segment.Text)
		if text == "" {
			// Silo skips empty segments itself; sending an untimed one is noise.
			continue
		}
		start, end, ok := cueSpanAfter(segment.Start, segment.End, result.DurationSeconds, previousEnd)
		if !ok {
			repaired++
			continue
		}
		if start != segment.Start || end != segment.End {
			repaired++
		}
		previousEnd = end
		words := timedWords(segment.Words, result.DurationSeconds)
		segments = append(segments, map[string]any{
			"id":    len(segments),
			"seek":  0,
			"start": start,
			"end":   end,
			"text":  text,
			"words": words,
		})
	}
	words := timedWords(result.Words, result.DurationSeconds)
	text := result.Text
	if len(words) == 0 && len(segments) == 0 {
		// Never send text without timed segments: Silo fails such a chunk.
		text = ""
	}
	return map[string]any{
		"task":     "transcribe",
		"language": result.Language,
		"duration": result.DurationSeconds,
		"text":     text,
		"segments": segments,
		"words":    words,
	}, repaired
}

// cueSpan fits one cue into the audio and reports whether it can be sent at
// all. A cue that is empty, non-finite or entirely past the end of the audio
// cannot be, and is dropped by the caller.
func cueSpan(start, end, duration float64) (float64, float64, bool) {
	if !finite(start) || !finite(end) {
		return 0, 0, false
	}
	if duration > 0 && start >= duration {
		return 0, 0, false
	}
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if duration > 0 && end > duration {
		end = duration
	}
	if end <= start {
		end = start + shortestCue
		if duration > 0 && end > duration {
			end = duration
			start = math.Max(0, end-shortestCue)
		}
	}
	return start, end, end > start
}

// cueSpanAfter fits one cue into the audio at or after floor, where floor is
// the end of the cue before it. It reports false for a cue that cannot be
// expressed without overtaking the previous one or running past the end of the
// audio, which the caller drops.
func cueSpanAfter(start, end, duration, floor float64) (float64, float64, bool) {
	start, end, ok := cueSpan(start, end, duration)
	if !ok {
		return 0, 0, false
	}
	if start < floor {
		start = floor
		if end <= start {
			end = start + shortestCue
		}
		if duration > 0 {
			if start >= duration {
				return 0, 0, false
			}
			if end > duration {
				end = duration
			}
		}
		if end <= start {
			return 0, 0, false
		}
	}
	return start, end, true
}

// timedWords renders the word timings, dropping the ones a player could not
// use: an untimed or backwards word is worse than no word.
func timedWords(words []cues.Word, duration float64) []map[string]any {
	out := make([]map[string]any, 0, len(words))
	for _, word := range words {
		text := strings.TrimSpace(word.Text)
		if text == "" || !finite(word.Start) || !finite(word.End) {
			continue
		}
		start := math.Max(word.Start, 0)
		end := word.End
		if duration > 0 && end > duration {
			end = duration
		}
		if end <= start {
			continue
		}
		out = append(out, map[string]any{
			"word":  text,
			"start": start,
			"end":   end,
		})
	}
	return out
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// workerError adapts the worker's structured failures to HTTP statuses.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    strings.ReplaceAll(code, "_", " "),
			"code":    code,
		},
	})
}
