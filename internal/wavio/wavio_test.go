package wavio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

// buildWAV renders a RIFF/WAVE file with the given format and samples, so the
// decoder is tested against bytes rather than a checked-in fixture.
func buildWAV(t *testing.T, sampleRate, channels, bits int, float bool, values []float64) []byte {
	t.Helper()
	bytesPerSample := bits / 8
	payload := make([]byte, 0, len(values)*bytesPerSample)
	for _, value := range values {
		switch {
		case float && bits == 32:
			buffer := make([]byte, 4)
			binary.LittleEndian.PutUint32(buffer, math.Float32bits(float32(value)))
			payload = append(payload, buffer...)
		case bits == 16:
			buffer := make([]byte, 2)
			binary.LittleEndian.PutUint16(buffer, uint16(int16(value*32767)))
			payload = append(payload, buffer...)
		case bits == 24:
			scaled := int32(value * 8388607)
			payload = append(payload, byte(scaled), byte(scaled>>8), byte(scaled>>16))
		case bits == 8:
			payload = append(payload, byte(int(value*127)+128))
		case bits == 32:
			buffer := make([]byte, 4)
			binary.LittleEndian.PutUint32(buffer, uint32(int32(value*2147483647)))
			payload = append(payload, buffer...)
		}
	}

	var out bytes.Buffer
	audioFormat := uint16(1)
	if float {
		audioFormat = 3
	}
	blockAlign := channels * bytesPerSample
	var header bytes.Buffer
	header.WriteString("RIFF")
	binary.Write(&header, binary.LittleEndian, uint32(36+len(payload)))
	header.WriteString("WAVE")
	header.WriteString("fmt ")
	binary.Write(&header, binary.LittleEndian, uint32(16))
	binary.Write(&header, binary.LittleEndian, audioFormat)
	binary.Write(&header, binary.LittleEndian, uint16(channels))
	binary.Write(&header, binary.LittleEndian, uint32(sampleRate))
	binary.Write(&header, binary.LittleEndian, uint32(sampleRate*blockAlign))
	binary.Write(&header, binary.LittleEndian, uint16(blockAlign))
	binary.Write(&header, binary.LittleEndian, uint16(bits))
	header.WriteString("data")
	binary.Write(&header, binary.LittleEndian, uint32(len(payload)))
	out.Write(header.Bytes())
	out.Write(payload)
	return out.Bytes()
}

func TestDecodeMonoPCM16(t *testing.T) {
	data := buildWAV(t, 16000, 1, 16, false, []float64{0, 0.5, -0.5, 1, -1})
	samples, info, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if info.SampleRate != 16000 || info.Channels != 1 || info.BitsPerSample != 16 {
		t.Errorf("info = %+v", info)
	}
	if info.Frames != 5 {
		t.Errorf("frames = %d, want 5", info.Frames)
	}
	if want := 5.0 / 16000; math.Abs(info.DurationSeconds-want) > 1e-9 {
		t.Errorf("duration = %v, want %v", info.DurationSeconds, want)
	}
	if math.Abs(float64(samples[0])) > 1e-6 || math.Abs(float64(samples[1])-0.5) > 1e-3 {
		t.Errorf("samples = %v", samples)
	}
	if math.Abs(float64(samples[4])+1) > 1e-3 {
		t.Errorf("last sample = %v, want -1", samples[4])
	}
}

// TestDecodeDownmixesStereo proves a stereo chunk is averaged to mono, which
// is what both models take.
func TestDecodeDownmixesStereo(t *testing.T) {
	// Left 1.0, right -1.0 in each frame: the mono mix must be silence.
	data := buildWAV(t, 16000, 2, 16, false, []float64{1, -1, 0.5, 0.5})
	samples, info, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if info.Channels != 2 || info.Frames != 2 {
		t.Fatalf("info = %+v", info)
	}
	if math.Abs(float64(samples[0])) > 1e-3 {
		t.Errorf("first frame = %v, want silence", samples[0])
	}
	if math.Abs(float64(samples[1])-0.5) > 1e-3 {
		t.Errorf("second frame = %v, want 0.5", samples[1])
	}
}

func TestDecodeOtherDepths(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		bits  int
		float bool
	}{
		{"8-bit", 8, false},
		{"24-bit", 24, false},
		{"32-bit float", 32, true},
		{"32-bit int", 32, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			data := buildWAV(t, 16000, 1, testCase.bits, testCase.float, []float64{0.25})
			samples, _, err := Decode(data)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if math.Abs(float64(samples[0])-0.25) > 0.01 {
				t.Errorf("sample = %v, want 0.25", samples[0])
			}
		})
	}
}

func TestDecodeRejectsNonWAV(t *testing.T) {
	cases := map[string][]byte{
		"empty":            {},
		"not riff":         []byte("ID3\x04\x00\x00\x00\x00\x00\x00hello there"),
		"riff not wave":    []byte("RIFF\x24\x00\x00\x00AVI "),
		"truncated header": []byte("RIFF\x00\x00\x00\x00WAVE"),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Decode(data); err == nil {
				t.Fatal("expected an error")
			} else if !errors.Is(err, ErrNotWAV) {
				t.Fatalf("error = %v, want ErrNotWAV", err)
			}
		})
	}
}

// TestDecodeSkipsUnknownChunks proves an extra chunk before the audio (ffmpeg
// writes one) does not confuse the reader.
func TestDecodeSkipsUnknownChunks(t *testing.T) {
	base := buildWAV(t, 16000, 1, 16, false, []float64{0.1, 0.2})
	var out bytes.Buffer
	out.Write(base[:12])
	out.WriteString("LIST")
	binary.Write(&out, binary.LittleEndian, uint32(4))
	out.Write([]byte("info"))
	out.Write(base[12:])
	samples, info, err := Decode(out.Bytes())
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if info.Frames != 2 || len(samples) != 2 {
		t.Errorf("frames = %d, samples = %d", info.Frames, len(samples))
	}
}
