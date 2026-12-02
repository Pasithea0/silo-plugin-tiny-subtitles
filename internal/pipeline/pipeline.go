// Package pipeline runs one audio chunk through the configured recognizer and
// then, when it can, through Desert Ant Align.
//
// The recognizer is either the on-device Voz worker or an OpenAI-compatible
// endpoint the operator runs locally; Align always runs in the worker. The
// result is words with timings, which is what Silo turns into subtitle cues.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/asr"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/cues"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/worker"
)

// Result is one transcribed chunk.
type Result struct {
	// Text is the whole chunk as text.
	Text string
	// Language is the language the recognizer reported, normalized to a code
	// when the recognizer named it in words (Whisper answers "english").
	Language string
	// DurationSeconds is the length of the audio.
	DurationSeconds float64
	// Words and Segments carry the same content at different granularities.
	Words    []cues.Word
	Segments []cues.Segment

	// Engine names the recognizer that ran ("voz" or "endpoint").
	Engine string
	// EngineSeconds is how long recognition took.
	EngineSeconds float64
	// RealtimeFactor is audio seconds per wall second, when known.
	RealtimeFactor float64
	// AlignRefined reports whether Align corrected any timing.
	AlignRefined bool
	// AlignCorrected counts the words Align moved.
	AlignCorrected int
	// AlignSeconds is how long refinement took.
	AlignSeconds float64
	// AlignSkipped explains why refinement did not run, when it did not.
	AlignSkipped string
	// AlignError records a refinement failure that did not fail the request.
	AlignError string
}

// Request is one transcription job.
type Request struct {
	AudioPath string
	Language  string
}

// Pipeline wires a recognizer and the refinement worker together.
type Pipeline struct {
	Settings config.Settings
	Workers  *worker.Pool
	Endpoint *asr.Endpoint
	Log      *slog.Logger
}

func (p *Pipeline) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}

// Ready reports whether the pipeline has everything its settings require. A
// requested refinement without a worker is not a failure: the recognizer's own
// timings are still a usable transcript, and the status page says what is
// degraded.
func (p *Pipeline) Ready() error {
	switch p.Settings.Engine {
	case config.EngineVoz:
		if p.Workers == nil {
			return fmt.Errorf("engine %q needs the node worker, which is not configured", config.EngineVoz)
		}
	case config.EngineEndpoint:
		if p.Endpoint == nil || !p.Endpoint.Configured() {
			return fmt.Errorf("engine %q needs asr_endpoint and asr_endpoint_model", config.EngineEndpoint)
		}
	default:
		return fmt.Errorf("unknown engine %q", p.Settings.Engine)
	}
	return nil
}

// Run transcribes one audio file and refines its word timings.
func (p *Pipeline) Run(ctx context.Context, request Request) (*Result, error) {
	if err := p.Ready(); err != nil {
		return nil, err
	}

	result := &Result{Engine: p.Settings.Engine}
	var rawWords []asr.Word
	var inlineSegments []asr.Segment

	switch p.Settings.Engine {
	case config.EngineVoz:
		transcribed, err := p.Workers.Transcribe(ctx, request.AudioPath, request.Language)
		if err != nil {
			return nil, recognizerError("voz", err)
		}
		result.Text = strings.TrimSpace(transcribed.Text)
		result.Language = strings.TrimSpace(transcribed.Language)
		result.DurationSeconds = transcribed.DurationSeconds
		result.EngineSeconds = transcribed.EngineSeconds
		result.RealtimeFactor = transcribed.RealtimeFactor
		for _, word := range transcribed.Words {
			rawWords = append(rawWords, asr.Word{Text: word.Text, Start: word.Start, End: word.End})
		}
	case config.EngineEndpoint:
		transcribed, err := p.Endpoint.Transcribe(ctx, request.AudioPath, request.Language)
		if err != nil {
			return nil, err
		}
		result.Text = transcribed.Text
		result.Language = transcribed.Language
		result.DurationSeconds = transcribed.DurationSeconds
		rawWords = transcribed.Words
		inlineSegments = transcribed.Segments
	}

	words := toCuesWords(rawWords)

	// Align only makes sense with word timings to correct, and it needs the
	// worker; without one the recognizer's own timings stand.
	switch {
	case !p.Settings.Refine:
		result.AlignSkipped = "disabled"
	case len(words) == 0:
		result.AlignSkipped = "no_word_timings"
	case p.Workers == nil:
		result.AlignSkipped = "worker_unavailable"
		p.log().Warn("refinement is enabled but no node worker is configured")
	default:
		language := NormalizeLanguage(result.Language, request.Language)
		refined, skipped, err := p.refine(ctx, request, language, rawWords, words)
		switch {
		case err != nil:
			// Refinement is an improvement, not the product: a recognizer
			// result with rougher timings beats no subtitles at all.
			result.AlignError = err.Error()
			p.log().Warn("align refinement failed", "error", err)
		case skipped != "":
			result.AlignSkipped = skipped
		default:
			words = refined
			result.AlignRefined = true
		}
	}

	// Nothing may sit outside the audio Silo sent: a cue before zero or past
	// the end of the chunk is not something a player can show. The recognizer
	// and Align both work on their own windows and can land a word on either
	// side of the boundary.
	if result.DurationSeconds > 0 {
		words = clampWords(words, result.DurationSeconds)
	}
	// Align refines each word on its own and can return them out of order or
	// overlapping; the words are answered alongside the cues, so they are put
	// back in order here rather than only when cues are built from them.
	words = cues.Order(words)

	switch {
	case len(words) > 0:
		result.Words = words
		result.Segments = cues.Build(words, cues.DefaultOptions())
		if result.Text == "" {
			result.Text = joinWords(words)
		}
	case len(inlineSegments) > 0:
		// The endpoint returned segments but no word timings: pass its own
		// segmentation through rather than inventing one.
		for _, segment := range inlineSegments {
			start, end := clampSpan(segment.Start, segment.End, result.DurationSeconds)
			if end <= start {
				continue
			}
			result.Segments = append(result.Segments, cues.Segment{
				Start: start,
				End:   end,
				Text:  segment.Text,
			})
		}
	}
	if result.DurationSeconds == 0 && len(result.Segments) > 0 {
		result.DurationSeconds = result.Segments[len(result.Segments)-1].End
	}
	result.Language = NormalizeLanguage(result.Language, request.Language)
	return result, nil
}

// refine runs Align over the recognizer's words and reports the result.
func (p *Pipeline) refine(ctx context.Context, request Request, language string, raw []asr.Word, words []cues.Word) ([]cues.Word, string, error) {
	if language == "" {
		// Align needs a language code: an empty one is not "unsupported", it
		// is unknown, and the model would treat it as a passthrough.
		return nil, "unknown_language", nil
	}
	refined, err := p.Workers.Refine(ctx, request.AudioPath, language, toWorkerWords(raw))
	if err != nil {
		return nil, "", err
	}
	if !refined.Refined {
		reason := refined.Skipped
		if reason == "" {
			reason = "unsupported_language"
		}
		return nil, reason, nil
	}
	out := make([]cues.Word, 0, len(refined.Words))
	for _, word := range refined.Words {
		out = append(out, cues.Word{Text: word.Text, Start: word.Start, End: word.End})
	}
	if len(out) != len(words) {
		return nil, "", fmt.Errorf("align returned %d words for %d", len(out), len(words))
	}
	return out, "", nil
}

// clampWords keeps every word inside the audio Silo sent. A word Align landed
// before the first sample is moved to zero; one that starts past the end of the
// chunk cannot be timed at all and is dropped.
func clampWords(words []cues.Word, duration float64) []cues.Word {
	out := make([]cues.Word, 0, len(words))
	for _, word := range words {
		start, end := clampSpan(word.Start, word.End, duration)
		if end <= 0 || (duration > 0 && start >= duration) {
			continue
		}
		out = append(out, cues.Word{Text: word.Text, Start: start, End: end})
	}
	return out
}

// clampSpan fits one span into [0, duration]. It reports 0, 0 for a span that
// cannot be expressed at all, so callers can drop it.
func clampSpan(start, end, duration float64) (float64, float64) {
	if math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(end) || math.IsInf(end, 0) {
		return 0, 0
	}
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if duration > 0 && end > duration {
		end = duration
		if end < start {
			end = start
		}
	}
	return start, end
}

func recognizerError(engine string, err error) error {
	var structured *worker.Error
	if errors.As(err, &structured) {
		return fmt.Errorf("%s: %s", engine, structured.Error())
	}
	return fmt.Errorf("%s: %w", engine, err)
}

func toWorkerWords(words []asr.Word) []worker.Word {
	out := make([]worker.Word, 0, len(words))
	for _, word := range words {
		out = append(out, worker.Word{Text: word.Text, Start: word.Start, End: word.End})
	}
	return out
}

func toCuesWords(words []asr.Word) []cues.Word {
	out := make([]cues.Word, 0, len(words))
	for _, word := range words {
		if strings.TrimSpace(word.Text) == "" {
			continue
		}
		out = append(out, cues.Word{Text: word.Text, Start: word.Start, End: word.End})
	}
	return out
}

func joinWords(words []cues.Word) string {
	parts := make([]string, 0, len(words))
	for _, word := range words {
		parts = append(parts, word.Text)
	}
	return strings.Join(parts, " ")
}

// languageNames maps the language names Whisper returns to their codes.
var languageNames = map[string]string{
	"english": "en", "spanish": "es", "french": "fr", "german": "de",
	"italian": "it", "portuguese": "pt", "japanese": "ja", "korean": "ko",
	"chinese": "zh", "dutch": "nl", "russian": "ru", "polish": "pl",
	"swedish": "sv", "danish": "da", "finnish": "fi", "norwegian": "no",
	"turkish": "tr", "arabic": "ar", "hindi": "hi", "czech": "cs",
	"greek": "el", "hebrew": "he", "hungarian": "hu", "romanian": "ro",
	"ukrainian": "uk", "vietnamese": "vi", "thai": "th", "indonesian": "id",
}

// NormalizeLanguage returns a lowercase language code. Silo sends a hint and
// endpoints answer with a code or a language name; Align and the status page
// both want the two-letter form.
func NormalizeLanguage(reported, hint string) string {
	for _, candidate := range []string{reported, hint} {
		trimmed := strings.ToLower(strings.TrimSpace(candidate))
		if trimmed == "" {
			continue
		}
		if name, ok := languageNames[trimmed]; ok {
			return name
		}
		if len(trimmed) >= 2 {
			return trimmed[:2]
		}
	}
	return ""
}
