// Package srt renders timed segments as SubRip and WebVTT documents, for the
// clients that ask for a subtitle file instead of JSON.
package srt

import (
	"fmt"
	"strings"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/cues"
)

// FormatSRT renders SubRip.
func FormatSRT(segments []cues.Segment) string {
	var builder strings.Builder
	for index, segment := range segments {
		text := cues.Wrap(segment.Text, 42)
		if text == "" {
			continue
		}
		fmt.Fprintf(&builder, "%d\n%s --> %s\n%s\n\n", index+1,
			timestamp(segment.Start, ","), timestamp(segment.End, ","), text)
	}
	return builder.String()
}

// FormatVTT renders WebVTT.
func FormatVTT(segments []cues.Segment) string {
	var builder strings.Builder
	builder.WriteString("WEBVTT\n\n")
	for index, segment := range segments {
		text := cues.Wrap(segment.Text, 42)
		if text == "" {
			continue
		}
		fmt.Fprintf(&builder, "%d\n%s --> %s\n%s\n\n", index+1,
			timestamp(segment.Start, "."), timestamp(segment.End, "."), text)
	}
	return builder.String()
}

// timestamp renders seconds as HH:MM:SS<sep>mmm.
func timestamp(seconds float64, separator string) string {
	if seconds < 0 {
		seconds = 0
	}
	millis := int(seconds*1000 + 0.5)
	hours := millis / 3600000
	millis -= hours * 3600000
	minutes := millis / 60000
	millis -= minutes * 60000
	secs := millis / 1000
	millis -= secs * 1000
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", hours, minutes, secs, separator, millis)
}
