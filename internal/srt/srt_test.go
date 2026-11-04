package srt

import (
	"strings"
	"testing"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/cues"
)

var sample = []cues.Segment{
	{Start: 0, End: 2.11, Text: "And so, my fellow Americans,"},
	{Start: 3.28, End: 4.28, Text: "ask not what your country can do for you"},
	{Start: 3661.5, End: 3662.25, Text: "past the hour"},
}

func TestFormatSRT(t *testing.T) {
	out := FormatSRT(sample)
	if !strings.HasPrefix(out, "1\n00:00:00,000 --> 00:00:02,110\nAnd so, my fellow Americans,\n\n") {
		t.Errorf("first cue = %q", out)
	}
	if !strings.Contains(out, "3\n01:01:01,500 --> 01:01:02,250\n") {
		t.Errorf("hour-long timestamp missing: %q", out)
	}
	if !strings.Contains(out, "ask not what your country can do for you") {
		t.Errorf("a 42-character cue fits one line: %q", out)
	}
	// A longer cue is wrapped at the cap.
	long := FormatSRT([]cues.Segment{{Start: 0, End: 4, Text: "ask not what your country can do for you ask what you can do for your country"}})
	if !strings.Contains(long, "\n") {
		t.Errorf("a 79-character cue should be wrapped: %q", long)
	}
}

func TestFormatVTT(t *testing.T) {
	out := FormatVTT(sample)
	if !strings.HasPrefix(out, "WEBVTT\n\n1\n00:00:00.000 --> 00:00:02.110\n") {
		t.Errorf("VTT header or first cue = %q", out)
	}
	if !strings.Contains(out, "00:00:00.000 --> 00:00:02.110") {
		t.Errorf("VTT timestamps use a dot: %q", out)
	}
	if strings.Contains(out, "00:00:00,000") {
		t.Errorf("VTT must not use SRT's comma separator: %q", out)
	}
}

func TestEmptySegments(t *testing.T) {
	for _, empty := range [][]cues.Segment{nil, {{Start: 0, End: 1, Text: "   "}}} {
		if out := FormatSRT(empty); out != "" {
			t.Errorf("FormatSRT(%v) = %q, want empty", empty, out)
		}
		if out := FormatVTT(empty); out != "WEBVTT\n\n" {
			t.Errorf("FormatVTT(%v) = %q, want just the header", empty, out)
		}
	}
}

func TestNegativeTimestampsClampToZero(t *testing.T) {
	out := FormatSRT([]cues.Segment{{Start: -3, End: 1, Text: "clamped"}})
	if !strings.Contains(out, "00:00:00,000 --> 00:00:01,000") {
		t.Errorf("negative start = %q", out)
	}
}

func TestTimestampRounding(t *testing.T) {
	out := FormatVTT([]cues.Segment{{Start: 1.9996, End: 2.0004, Text: "rounded"}})
	if !strings.Contains(out, "00:00:02.000 --> 00:00:02.000") {
		t.Errorf("rounding = %q", out)
	}
}
