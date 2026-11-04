// Package wavio reads the WAV audio Silo sends: 16 kHz mono PCM chunks cut
// from the media file by the server's ffmpeg.
package wavio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
)

// Info describes a decoded WAV file.
type Info struct {
	SampleRate      int
	Channels        int
	BitsPerSample   int
	Frames          int
	DurationSeconds float64
}

// ErrNotWAV marks audio that is not a RIFF/WAVE file.
var ErrNotWAV = errors.New("audio is not a RIFF/WAVE file")

// ReadFile reads path and returns mono float32 samples in [-1, 1] plus file
// metadata. Stereo and higher channel counts are downmixed.
func ReadFile(path string) ([]float32, Info, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, Info{}, fmt.Errorf("read audio %q: %w", path, err)
	}
	return Decode(data)
}

// Decode parses an in-memory WAV file.
func Decode(data []byte) ([]float32, Info, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, Info{}, ErrNotWAV
	}

	var (
		info        Info
		audioFormat uint16
		payload     []byte
	)
	for offset := 12; offset+8 <= len(data); {
		id := string(data[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		end := offset + 8 + size
		if end > len(data) {
			end = len(data)
		}
		body := data[offset+8 : end]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, Info{}, fmt.Errorf("%w: fmt chunk is too short", ErrNotWAV)
			}
			audioFormat = binary.LittleEndian.Uint16(body[0:2])
			info.Channels = int(binary.LittleEndian.Uint16(body[2:4]))
			info.SampleRate = int(binary.LittleEndian.Uint32(body[4:8]))
			info.BitsPerSample = int(binary.LittleEndian.Uint16(body[14:16]))
		case "data":
			payload = body
		}
		offset += 8 + size
		if size%2 == 1 {
			offset++
		}
	}
	if info.SampleRate <= 0 || info.Channels <= 0 || info.BitsPerSample <= 0 {
		return nil, Info{}, fmt.Errorf("%w: fmt chunk is missing or incomplete", ErrNotWAV)
	}
	if payload == nil {
		return nil, Info{}, fmt.Errorf("%w: data chunk is missing", ErrNotWAV)
	}
	switch audioFormat {
	case 1, 3, 0xFFFE: // PCM, IEEE float, WAVE_FORMAT_EXTENSIBLE
	default:
		return nil, Info{}, fmt.Errorf("%w: unsupported audio format %d", ErrNotWAV, audioFormat)
	}

	bytesPerSample := info.BitsPerSample / 8
	if bytesPerSample == 0 {
		return nil, Info{}, fmt.Errorf("%w: unsupported bit depth %d", ErrNotWAV, info.BitsPerSample)
	}
	frames := len(payload) / (bytesPerSample * info.Channels)
	samples := make([]float32, frames)
	for frame := 0; frame < frames; frame++ {
		var sum float64
		for channel := 0; channel < info.Channels; channel++ {
			at := (frame*info.Channels + channel) * bytesPerSample
			sum += float64(sampleAt(payload[at:at+bytesPerSample], info.BitsPerSample, audioFormat == 3))
		}
		samples[frame] = float32(sum / float64(info.Channels))
	}

	info.Frames = frames
	info.DurationSeconds = float64(frames) / float64(info.SampleRate)
	return samples, info, nil
}

func sampleAt(raw []byte, bits int, float bool) float32 {
	if float && bits == 32 {
		return math.Float32frombits(binary.LittleEndian.Uint32(raw))
	}
	switch bits {
	case 8:
		return (float32(raw[0]) - 128) / 128
	case 16:
		return float32(int16(binary.LittleEndian.Uint16(raw))) / 32768
	case 24:
		value := int32(raw[0]) | int32(raw[1])<<8 | int32(int8(raw[2]))<<16
		return float32(value) / 8388608
	case 32:
		return float32(int32(binary.LittleEndian.Uint32(raw))) / 2147483648
	default:
		return 0
	}
}
