package cues

import (
	"strings"
	"testing"
)

// utterWords spreads n words evenly from start, 0.3s each with no gaps.
func utterWords(text string, start float64) []Word {
	words := []Word{}
	at := start
	for _, token := range strings.Fields(text) {
		words = append(words, Word{Text: token, Start: at, End: at + 0.3})
		at += 0.3
	}
	return words
}

func TestBuildSplitsOnLongPause(t *testing.T) {
	words := []Word{
		{Text: "Hello", Start: 0, End: 0.4},
		{Text: "there", Start: 0.45, End: 0.9},
		// A two second pause.
		{Text: "Goodbye", Start: 2.9, End: 3.3},
	}
	segments := Build(words, Options{})
	if len(segments) != 2 {
		t.Fatalf("segments = %d, want 2: %+v", len(segments), segments)
	}
	if segments[0].Text != "Hello there" || segments[1].Text != "Goodbye" {
		t.Errorf("segment texts = %q / %q", segments[0].Text, segments[1].Text)
	}
	if segments[0].Start != 0 || segments[1].Start != 2.9 {
		t.Errorf("starts = %v / %v", segments[0].Start, segments[1].Start)
	}
	if len(segments[0].Words) != 2 || len(segments[1].Words) != 1 {
		t.Errorf("word counts = %d / %d", len(segments[0].Words), len(segments[1].Words))
	}
}

func TestBuildSplitsAtSentenceEnd(t *testing.T) {
	words := utterWords("We went to the cinema yesterday evening.", 0)
	words = append(words, utterWords("The film was long.", words[len(words)-1].End+0.05)...)
	segments := Build(words, Options{})
	if len(segments) != 2 {
		t.Fatalf("segments = %d, want 2: %+v", len(segments), segments)
	}
	if !strings.HasSuffix(segments[0].Text, "evening.") {
		t.Errorf("first segment = %q, want it to end at the sentence", segments[0].Text)
	}
}

// TestBuildKeepsShortSentencesTogether proves a one-word line does not become
// its own cue.
func TestBuildKeepsShortSentencesTogether(t *testing.T) {
	words := []Word{
		{Text: "Yes.", Start: 0, End: 0.4},
		{Text: "That", Start: 0.45, End: 0.7},
		{Text: "works", Start: 0.75, End: 1.0},
	}
	segments := Build(words, Options{})
	if len(segments) != 1 {
		t.Fatalf("segments = %d, want the three words in one cue: %+v", len(segments), segments)
	}
}

func TestBuildHonoursMaxChars(t *testing.T) {
	long := utterWords(strings.Repeat("word ", 40), 0)
	segments := Build(long, Options{MaxChars: 40, MinCharsBeforeSentenceBreak: 10, MaxDuration: 60, MaxGap: 60})
	if len(segments) < 3 {
		t.Fatalf("segments = %d, want several short cues", len(segments))
	}
	for _, segment := range segments {
		if len(segment.Text) > 45 {
			t.Errorf("segment %q is %d characters", segment.Text, len(segment.Text))
		}
	}
}

func TestBuildHonoursMaxDuration(t *testing.T) {
	words := utterWords(strings.Repeat("word ", 30), 0)
	segments := Build(words, Options{MaxDuration: 2, MaxChars: 1000, MinCharsBeforeSentenceBreak: 1000, MaxGap: 60})
	for _, segment := range segments {
		if segment.End-segment.Start > 2.5 {
			t.Errorf("segment %v..%v is longer than the cap", segment.Start, segment.End)
		}
	}
}

// TestBuildExtendsAFlash proves a cue too short to read is stretched, but
// never over the next cue.
func TestBuildExtendsAFlash(t *testing.T) {
	words := []Word{
		{Text: "Blink", Start: 0, End: 0.2},
		// The next cue starts 5s later, so the stretch is allowed.
		{Text: "Later", Start: 5, End: 5.4},
	}
	segments := Build(words, Options{})
	if got := segments[0].End - segments[0].Start; got < 0.79 {
		t.Errorf("first cue lasts %v, want at least the minimum", got)
	}
	if segments[0].End > segments[1].Start {
		t.Errorf("first cue ends at %v, past the next cue at %v", segments[0].End, segments[1].Start)
	}
}

func TestBuildSkipsEmptyWords(t *testing.T) {
	segments := Build([]Word{{Text: ""}}, Options{})
	if segments != nil {
		t.Errorf("segments = %+v, want none", segments)
	}
	if segments := Build(nil, Options{}); segments != nil {
		t.Errorf("segments = %+v, want none", segments)
	}
}

func TestBuildRepairsInvertedTimings(t *testing.T) {
	// A word whose end precedes its start has no usable span, but its text is
	// still what was said: it is kept as a zero-length word at its start
	// instead of being dropped, and the cue it lands in is stretched to a
	// readable minimum.
	words := []Word{
		{Text: "ok", Start: 1, End: 1.4},
		{Text: "broken", Start: 3, End: 2},
		{Text: "fine", Start: 3.1, End: 3.5},
	}
	segments := Build(words, Options{})
	if len(segments) != 2 {
		t.Fatalf("segments = %d, want 2: %+v", len(segments), segments)
	}
	if segments[1].Text != "broken fine" {
		t.Errorf("second segment = %q", segments[1].Text)
	}
	if segments[1].Start != 3 {
		t.Errorf("second segment starts at %v, want the word's own start", segments[1].Start)
	}
	if segments[1].End <= segments[1].Start {
		t.Errorf("second segment has no span: %+v", segments[1])
	}
}

func TestBuildKeepsCuesInsideTheAudio(t *testing.T) {
	// Align can nudge a word before the first sample of the chunk it was given.
	// Silo rejects a whole chunk whose segment starts below zero, so no cue may.
	segments := Build([]Word{
		{Text: "start", Start: -0.08, End: 0.30},
		{Text: "of", Start: 0.32, End: 0.50},
		{Text: "speech.", Start: 0.52, End: 0.90},
	}, Options{})
	if len(segments) == 0 {
		t.Fatal("no segments")
	}
	for _, segment := range segments {
		if segment.Start < 0 {
			t.Errorf("segment %+v starts before the audio", segment)
		}
		if segment.End <= segment.Start {
			t.Errorf("segment %+v has no span", segment)
		}
	}
	if segments[0].Start != 0 {
		t.Errorf("first cue starts at %v, want 0", segments[0].Start)
	}
	if segments[0].Words[0].Start != 0 {
		t.Errorf("first word starts at %v, want 0", segments[0].Words[0].Start)
	}
}

func TestBuildOrdersWordsItWasGiven(t *testing.T) {
	// Align refines each word against the audio on its own, so the words can
	// come back out of order; a cue built from them must still be monotonic.
	segments := Build([]Word{
		{Text: "third.", Start: 2.0, End: 2.4},
		{Text: "first", Start: 0.0, End: 0.4},
		{Text: "second", Start: 1.0, End: 1.4},
	}, Options{})
	previous := -1.0
	for _, segment := range segments {
		if segment.Start < previous {
			t.Errorf("cue starts at %v, before the previous cue at %v", segment.Start, previous)
		}
		previous = segment.Start
	}
	if len(segments) == 0 || !strings.HasPrefix(segments[0].Text, "first") {
		t.Fatalf("first cue = %+v, want it to begin with the earliest word", segments)
	}
}

func TestMinimumDurationDoesNotSwallowSilence(t *testing.T) {
	// A short cue followed by a long pause must not stretch over the pause.
	segments := Build([]Word{
		{Text: "yes.", Start: 0.0, End: 0.2},
		{Text: "later.", Start: 12.0, End: 12.4},
	}, Options{})
	if len(segments) != 2 {
		t.Fatalf("segments = %+v, want 2", segments)
	}
	if segments[0].End > 1.5 {
		t.Errorf("first cue ends at %v, want it to stay near its own word", segments[0].End)
	}
}

func TestBuildNeverStretchesACueOverTheNext(t *testing.T) {
	// Reported in #1: a cue too short to read was stretched to the minimum
	// duration and ran over the cue that followed it (a segment ended at
	// 11.394 while the next one started at 11.36). A track is played in
	// order, so a cue may never end after the next one starts, even when the
	// alternative is a cue that is shorter than the minimum.
	words := []Word{
		{Text: "Extraordinarily long sentence.", Start: 11.0, End: 11.194},
		{Text: "Next", Start: 11.36, End: 11.7},
	}
	segments := Build(words, Options{})
	if len(segments) != 2 {
		t.Fatalf("segments = %+v, want two cues", segments)
	}
	if segments[0].End > segments[1].Start {
		t.Errorf("first cue ends at %v, past the next cue at %v", segments[0].End, segments[1].Start)
	}
}

func TestOrderRepairsAlignTimings(t *testing.T) {
	// Align corrects each word on its own, so it can return them out of
	// order, before zero, or overlapping its neighbour. Order makes the
	// sequence something a subtitle track can carry.
	words := Order([]Word{
		{Text: "third", Start: 11.36, End: 11.5},
		{Text: "first", Start: -0.077, End: 0.4},
		{Text: "second", Start: 0.39, End: 11.394},
		{Text: "past", Start: 11.394, End: 11.2},
	})
	if len(words) != 4 {
		t.Fatalf("words = %+v, want all four kept", words)
	}
	if words[0].Text != "first" || words[1].Text != "second" || words[2].Text != "third" {
		t.Fatalf("word order = %q %q %q %q", words[0].Text, words[1].Text, words[2].Text, words[3].Text)
	}
	previousEnd := -1.0
	for _, word := range words {
		if word.Start < 0 {
			t.Errorf("%q starts before the audio at %v", word.Text, word.Start)
		}
		if word.Start < previousEnd {
			t.Errorf("%q starts at %v, before the previous word ends at %v", word.Text, word.Start, previousEnd)
		}
		if word.End <= word.Start {
			t.Errorf("%q has no span: %+v", word.Text, word)
		}
		previousEnd = word.End
	}
	if words[0].Start != 0 {
		t.Errorf("first word starts at %v, want 0", words[0].Start)
	}
}

func TestWrap(t *testing.T) {
	if got := Wrap("short line", 42); got != "short line" {
		t.Errorf("Wrap of a short line = %q", got)
	}
	if got := Wrap("", 42); got != "" {
		t.Errorf("Wrap of nothing = %q, want empty", got)
	}
	// A cue longer than two lines at the cap is split into two balanced lines
	// rather than losing words.
	long := strings.Repeat("word ", 20)
	wrapped := Wrap(long, 42)
	lines := strings.Split(wrapped, "\n")
	if len(lines) != 2 {
		t.Fatalf("Wrap produced %d lines, want 2: %q", len(lines), wrapped)
	}
	for _, line := range lines {
		if len(line) > 60 {
			t.Errorf("line %q is %d characters", line, len(line))
		}
	}
	if strings.Join(strings.Fields(strings.ReplaceAll(wrapped, "\n", " ")), " ") != strings.Join(strings.Fields(long), " ") {
		t.Error("Wrap lost or reordered words")
	}
}
