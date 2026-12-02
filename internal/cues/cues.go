// Package cues turns word-level timings into timed subtitle cues.
//
// Silo builds its own cues from the word timings it receives, but it also
// stores and serves the segments a provider returns, and every other client of
// this endpoint expects readable segments. The rules here are the usual
// subtitle ones: break at sentence ends, at long gaps, and when a cue would
// outgrow two lines.
package cues

import (
	"math"
	"sort"
	"strings"
)

// Word is one recognized word with its timing in seconds.
type Word struct {
	Text  string
	Start float64
	End   float64
}

// Segment is one timed cue.
type Segment struct {
	Start float64
	End   float64
	Text  string
	Words []Word
}

// Options tunes cue building. Zero values fall back to DefaultOptions.
type Options struct {
	// MaxChars is the longest cue text before a break is forced.
	MaxChars int
	// MaxDuration is the longest cue, in seconds.
	MaxDuration float64
	// MaxGap is the silence between words that starts a new cue.
	MaxGap float64
	// MinDuration extends a very short cue when the next cue allows it.
	MinDuration float64
	// MinCharsBeforeSentenceBreak keeps a sentence-ending word from ending a
	// cue that is still too short to read.
	MinCharsBeforeSentenceBreak int
}

// DefaultOptions are the subtitle defaults this plugin ships.
func DefaultOptions() Options {
	return Options{
		MaxChars:                    84,
		MaxDuration:                 7,
		MaxGap:                      0.8,
		MinDuration:                 0.8,
		MinCharsBeforeSentenceBreak: 24,
	}
}

func (o Options) withDefaults() Options {
	defaults := DefaultOptions()
	if o.MaxChars <= 0 {
		o.MaxChars = defaults.MaxChars
	}
	if o.MaxDuration <= 0 {
		o.MaxDuration = defaults.MaxDuration
	}
	if o.MaxGap <= 0 {
		o.MaxGap = defaults.MaxGap
	}
	if o.MinDuration <= 0 {
		o.MinDuration = defaults.MinDuration
	}
	if o.MinCharsBeforeSentenceBreak <= 0 {
		o.MinCharsBeforeSentenceBreak = defaults.MinCharsBeforeSentenceBreak
	}
	return o
}

// minWordDuration is the shortest span a word may keep. Align can land two
// words on the same instant, and a cue built from them would end where it
// starts, which Silo refuses.
const minWordDuration = 0.01

// Order repairs word timings so the sequence can be carried by a subtitle
// track: every word has text and finite timings, starts at or after zero, is
// sorted by start, begins no earlier than the previous word ends, and ends
// after it starts. A recognizer places each word independently and Align
// corrects each one against the audio, so any of those can come back wrong.
func Order(words []Word) []Word {
	clean := make([]Word, 0, len(words))
	for _, word := range words {
		text := strings.TrimSpace(word.Text)
		if text == "" || !finite(word.Start) || !finite(word.End) {
			continue
		}
		start, end := word.Start, word.End
		// Align can place a word slightly before the first sample of the
		// audio it was given; a word at or before zero has no span to show.
		if start < 0 {
			start = 0
		}
		if end <= 0 {
			continue
		}
		if end < start {
			end = start
		}
		clean = append(clean, Word{Text: text, Start: start, End: end})
	}
	if len(clean) == 0 {
		return nil
	}
	sort.SliceStable(clean, func(i, j int) bool {
		if clean[i].Start != clean[j].Start {
			return clean[i].Start < clean[j].Start
		}
		return clean[i].End < clean[j].End
	})
	previousEnd := 0.0
	for i := range clean {
		if clean[i].Start < previousEnd {
			clean[i].Start = previousEnd
		}
		if clean[i].End < clean[i].Start+minWordDuration {
			clean[i].End = clean[i].Start + minWordDuration
		}
		previousEnd = clean[i].End
	}
	return clean
}

// Build groups words into cues. Words need not arrive ordered: a recognizer
// and Align both refine a word's start independently of its neighbours, so
// Build orders them first (see Order). Every cue it returns is usable as a
// subtitle span: it starts at or after zero, it ends after it starts, and it
// never runs past the cue that follows it, which is what Silo validates
// before it accepts a chunk.
func Build(words []Word, options Options) []Segment {
	opts := options.withDefaults()
	clean := Order(words)
	if len(clean) == 0 {
		return nil
	}

	var (
		segments []Segment
		current  []Word
		chars    int
	)
	flush := func() {
		if len(current) == 0 {
			return
		}
		segments = append(segments, Segment{
			Start: current[0].Start,
			End:   current[len(current)-1].End,
			Text:  join(current),
			Words: current,
		})
		current = nil
		chars = 0
	}

	for i, word := range clean {
		if len(current) > 0 {
			previous := current[len(current)-1]
			gap := word.Start - previous.End
			projected := currentDuration(current, word)
			switch {
			case gap > opts.MaxGap:
				flush()
			case projected > opts.MaxDuration:
				flush()
			case chars+len(word.Text)+1 > opts.MaxChars && chars >= opts.MinCharsBeforeSentenceBreak:
				flush()
			case endsSentence(previous.Text) && chars >= opts.MinCharsBeforeSentenceBreak:
				flush()
			}
		}
		current = append(current, word)
		chars += len(word.Text) + 1
		_ = i
	}
	flush()

	applyMinimumDuration(segments, opts)
	return segments
}

func currentDuration(current []Word, next Word) float64 {
	return next.End - current[0].Start
}

// applyMinimumDuration stretches a cue that would flash by, but only into the
// silence that follows it: a cue may never end after the next one starts, and
// a cue that has no room to grow stays short. Growing past the next cue puts
// two subtitles on screen at once, which players render out of order and Silo
// rejects.
func applyMinimumDuration(segments []Segment, opts Options) {
	for i := range segments {
		if segments[i].End-segments[i].Start >= opts.MinDuration {
			continue
		}
		// Extend by at most MinDuration, and never into the next cue: a short
		// cue followed by a long silence must not hang over that silence.
		limit := segments[i].End + opts.MinDuration
		if i+1 < len(segments) && segments[i+1].Start < limit {
			limit = segments[i+1].Start
		}
		if limit > segments[i].End {
			segments[i].End = limit
		}
	}
}

// finite reports whether a timing can be written as a JSON number and
// compared: NaN and the infinities cannot.
func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func join(words []Word) string {
	parts := make([]string, 0, len(words))
	for _, word := range words {
		parts = append(parts, word.Text)
	}
	return strings.Join(parts, " ")
}

func endsSentence(text string) bool {
	trimmed := strings.TrimRight(text, `"'”)`)
	if trimmed == "" {
		return false
	}
	switch last := rune(trimmed[len(trimmed)-1]); last {
	case '.', '!', '?', '…', '。', '！', '？':
		return true
	default:
		return false
	}
}

// Wrap breaks cue text into at most two lines, so SRT and VTT consumers render
// it the way players expect. A cue whose words need more than two lines at
// maxChars is split into two balanced lines instead: the caller is expected to
// keep cues within the cap, and losing words is never the right answer.
func Wrap(text string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 42
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return ""
	}
	var lines []string
	line := ""
	for _, word := range words {
		switch {
		case line == "":
			line = word
		case len(line)+1+len(word) <= maxChars:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	lines = append(lines, line)
	if len(lines) <= 2 {
		return strings.Join(lines, "\n")
	}
	return splitInTwo(words)
}

// splitInTwo divides words into two lines of similar length.
func splitInTwo(words []string) string {
	total := 0
	for _, word := range words {
		total += len(word) + 1
	}
	split, running := len(words), 0
	for index, word := range words {
		running += len(word) + 1
		if running >= total/2 {
			split = index + 1
			break
		}
	}
	if split >= len(words) {
		split = len(words) - 1
	}
	return strings.Join(words[:split], " ") + "\n" + strings.Join(words[split:], " ")
}
