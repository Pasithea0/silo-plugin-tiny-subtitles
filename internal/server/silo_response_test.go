package server

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/cues"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/pipeline"
)

// siloRejects answers whether Silo would refuse this response body, using the
// rules from silo-server's transcription client (internal/ai/llm/transcribe.go):
// verbose_json segments must be present, every segment with text needs both
// timestamps, start must not be negative and end must be after start, and text
// without timed segments is unusable. One rejection fails the whole subtitle
// job and is not retried.
func siloRejects(t *testing.T, payload any) string {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		return "encode: " + err.Error()
	}
	var parsed struct {
		Text     string `json:"text"`
		Segments *[]struct {
			Start *float64 `json:"start"`
			End   *float64 `json:"end"`
			Text  string   `json:"text"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "decode: " + err.Error()
	}
	if parsed.Segments == nil {
		return "no segments field"
	}
	timed := 0
	for _, segment := range *parsed.Segments {
		if segment.Text == "" {
			continue
		}
		if segment.Start == nil || segment.End == nil {
			return "segment without timestamps: " + segment.Text
		}
		if *segment.Start < 0 {
			return "segment starts before zero: " + segment.Text
		}
		if *segment.End <= *segment.Start {
			return "segment ends at or before its start: " + segment.Text
		}
		timed++
	}
	if timed == 0 && parsed.Text != "" {
		return "text without timed segments"
	}
	return ""
}

func TestVerboseJSONIsAlwaysUsableBySilo(t *testing.T) {
	cases := []struct {
		name   string
		result *pipeline.Result
	}{
		{
			name: "align nudged the first word before zero",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Text:            "and then",
				Segments: []cues.Segment{{
					Start: -0.021,
					End:   1.4,
					Text:  "and then",
					Words: []cues.Word{{Text: "and", Start: -0.021, End: 0.3}, {Text: "then", Start: 0.4, End: 1.4}},
				}},
			},
		},
		{
			name: "zero-length segment",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Text:            "hm",
				Segments:        []cues.Segment{{Start: 4, End: 4, Text: "hm"}},
			},
		},
		{
			name: "backwards segment",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Segments:        []cues.Segment{{Start: 9, End: 2, Text: "backwards"}},
			},
		},
		{
			name: "segment past the end of the chunk",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Segments:        []cues.Segment{{Start: 29.7, End: 31.2, Text: "tail"}},
			},
		},
		{
			name: "not-a-number timing",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Segments: []cues.Segment{
					{Start: math.NaN(), End: math.NaN(), Text: "nan"},
					{Start: math.Inf(1), End: math.Inf(1), Text: "inf"},
					{Start: 2, End: 3, Text: "fine"},
				},
			},
		},
		{
			name: "empty text segment next to a real one",
			result: &pipeline.Result{
				DurationSeconds: 30,
				Segments: []cues.Segment{
					{Start: 0, End: 0, Text: "  "},
					{Start: 1, End: 2, Text: "real"},
				},
			},
		},
		{
			name:   "no speech at all",
			result: &pipeline.Result{DurationSeconds: 30, Text: "leftover text"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			payload, _ := verboseJSON(test.result)
			if reason := siloRejects(t, payload); reason != "" {
				t.Fatalf("Silo would reject the chunk: %s\n%v", reason, payload)
			}
		})
	}
}

func TestVerboseJSONKeepsWhatItRepairs(t *testing.T) {
	// Repairing a span must not cost the words: the cue and its text stay.
	payload, repaired := verboseJSON(&pipeline.Result{
		DurationSeconds: 30,
		Segments: []cues.Segment{{
			Start: -0.02,
			End:   1.0,
			Text:  "kept",
			Words: []cues.Word{{Text: "kept", Start: -0.02, End: 1.0}},
		}},
	})
	if repaired != 1 {
		t.Errorf("repaired = %d, want the one moved span", repaired)
	}
	segments, _ := payload["segments"].([]map[string]any)
	if len(segments) != 1 || segments[0]["text"] != "kept" {
		t.Fatalf("segments = %+v, want the cue and its text kept", segments)
	}
	if start, _ := segments[0]["start"].(float64); start != 0 {
		t.Errorf("start = %v, want 0", start)
	}
}

func TestVerboseJSONKeepsSegmentsInOrder(t *testing.T) {
	// Reported in #1: one segment started at 11.36 while the segment before
	// it still ended at 11.394. Whatever built the cues, the answer must not
	// hand Silo a cue that overtakes its neighbour.
	payload, repaired := verboseJSON(&pipeline.Result{
		DurationSeconds: 30,
		Segments: []cues.Segment{
			{Start: 10.9, End: 11.394, Text: "first"},
			{Start: 11.36, End: 11.8, Text: "second"},
			{Start: 11.7, End: 12.0, Text: "third"},
		},
	})
	if repaired == 0 {
		t.Error("repaired = 0, want the overtaking cues counted")
	}
	segments, _ := payload["segments"].([]map[string]any)
	if len(segments) != 3 {
		t.Fatalf("segments = %+v, want all three kept", segments)
	}
	previousEnd := -1.0
	for _, segment := range segments {
		start, _ := segment["start"].(float64)
		end, _ := segment["end"].(float64)
		if start < previousEnd {
			t.Errorf("segment %v starts at %v, before the previous one ends at %v", segment["id"], start, previousEnd)
		}
		if end <= start {
			t.Errorf("segment %v has no span: %+v", segment["id"], segment)
		}
		previousEnd = end
	}
}

func TestVerboseJSONSpeechFreeChunkIsEmpty(t *testing.T) {
	// A chunk with no speech must not carry text: Silo fails text that has no
	// timed segment to show it in.
	payload, _ := verboseJSON(&pipeline.Result{DurationSeconds: 30, Text: "  "})
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Text     string            `json:"text"`
		Segments []json.RawMessage `json:"segments"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Text != "" {
		t.Errorf("text = %q, want it cleared", decoded.Text)
	}
	if decoded.Segments == nil || len(decoded.Segments) != 0 {
		t.Errorf("segments = %v, want an empty array (never null)", decoded.Segments)
	}
	if !bytes.Contains(body, []byte(`"segments":[]`)) {
		t.Errorf("body = %s, want segments rendered as []", body)
	}
}
