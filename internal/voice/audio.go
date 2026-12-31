package voice

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// TargetSampleRate is the 16 kHz mono PCM16LE rate expected by Gemini Live
	// and local Whisper/STT endpoints.
	TargetSampleRate = 16000
	// MinSampleRate and MaxSampleRate bound the input rates that are accepted.
	// The lower bound also bounds how much resampling can grow a buffer.
	MinSampleRate = 8000
	MaxSampleRate = 192000
	// MaxPCMBytes bounds one PCM16LE buffer.
	MaxPCMBytes = 16 << 20
)

// ValidatePCM16LE refuses audio that no path here can handle.
func ValidatePCM16LE(pcm []byte, sampleRate int) error {
	switch {
	case sampleRate < MinSampleRate || sampleRate > MaxSampleRate:
		return fmt.Errorf("sample rate %d is outside %d-%d Hz", sampleRate, MinSampleRate, MaxSampleRate)
	case len(pcm)%2 != 0:
		return errors.New("pcm16le byte length must be even")
	case len(pcm) > MaxPCMBytes:
		return fmt.Errorf("audio is larger than %d bytes", MaxPCMBytes)
	}
	return nil
}

// ResamplePCM16LE resamples signed 16-bit little-endian mono PCM audio from
// fromRate Hz to toRate Hz using linear interpolation. If fromRate == toRate,
// a copy of pcm is returned unchanged.
func ResamplePCM16LE(pcm []byte, fromRate, toRate int) ([]byte, error) {
	if fromRate <= 0 || toRate <= 0 {
		return nil, fmt.Errorf("invalid sample rate: from=%d to=%d", fromRate, toRate)
	}
	if len(pcm)%2 != 0 {
		return nil, errors.New("pcm16le byte length must be even")
	}
	if len(pcm) == 0 {
		return []byte{}, nil
	}
	if fromRate == toRate {
		out := make([]byte, len(pcm))
		copy(out, pcm)
		return out, nil
	}
	inSamples := len(pcm) / 2
	outSamples := int(math.Round(float64(inSamples) * float64(toRate) / float64(fromRate)))
	if outSamples < 1 {
		outSamples = 1
	}
	out := make([]byte, outSamples*2)
	ratio := float64(fromRate) / float64(toRate)
	for i := 0; i < outSamples; i++ {
		srcPos := float64(i) * ratio
		idx0 := int(srcPos)
		if idx0 >= inSamples-1 {
			s := int16(binary.LittleEndian.Uint16(pcm[(inSamples-1)*2:]))
			binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
			continue
		}
		frac := srcPos - float64(idx0)
		s0 := float64(int16(binary.LittleEndian.Uint16(pcm[idx0*2:])))
		s1 := float64(int16(binary.LittleEndian.Uint16(pcm[(idx0+1)*2:])))
		interp := math.Round(s0 + (s1-s0)*frac)
		if interp > math.MaxInt16 {
			interp = math.MaxInt16
		} else if interp < math.MinInt16 {
			interp = math.MinInt16
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(interp)))
	}
	return out, nil
}

// EncodeWAV wraps raw signed 16-bit little-endian PCM bytes in a standard RIFF
// WAV container.
func EncodeWAV(pcm []byte, sampleRate, channels int) ([]byte, error) {
	if sampleRate <= 0 {
		return nil, fmt.Errorf("invalid sample rate: %d", sampleRate)
	}
	if channels <= 0 || channels > 2 {
		return nil, fmt.Errorf("unsupported channel count: %d", channels)
	}
	if len(pcm)%2 != 0 {
		return nil, errors.New("pcm16le byte length must be even")
	}
	const bitsPerSample = 16
	blockAlign := channels * (bitsPerSample / 8)
	byteRate := sampleRate * blockAlign
	dataLen := uint32(len(pcm))
	riffLen := 36 + dataLen

	var buf bytes.Buffer
	buf.Grow(44 + len(pcm))
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, riffLen)
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16)) // PCM chunk size
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))  // PCM format
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(byteRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(blockAlign))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, dataLen)
	buf.Write(pcm)
	return buf.Bytes(), nil
}
