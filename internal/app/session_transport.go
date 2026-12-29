package app

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// SessionProtocolVersion matches walidboulanouar/freefall protocol v1.
const SessionProtocolVersion = 1

// SessionStreamFrameType tags multiplexed binary transport frames.
type SessionStreamFrameType byte

const (
	// FrameTypeJSONControl carries a UTF-8 JSON SessionEvent payload.
	FrameTypeJSONControl SessionStreamFrameType = 0x01
	// FrameTypePCM16Audio carries a binary PCM16AudioFrame (compact header + raw little-endian PCM16 samples).
	FrameTypePCM16Audio SessionStreamFrameType = 0x02
)

// MaxSessionFrameBytes bounds a single control or audio frame on the wire (4 MiB).
const MaxSessionFrameBytes = 4 << 20

// AudioDirection marks whether a PCM16 audio frame is operator microphone input
// or model spoken output.
type AudioDirection byte

const (
	AudioDirectionInput  AudioDirection = 0x01
	AudioDirectionOutput AudioDirection = 0x02
)

// DefaultAudioSampleRateHz is the standard 16 kHz mono PCM16 rate for live voice.
const DefaultAudioSampleRateHz uint32 = 16000

// OverlayKind names a portable drawing primitive emitted in guide mode.
type OverlayKind string

const (
	OverlayHighlight OverlayKind = "highlight"
	OverlayBox       OverlayKind = "box"
	OverlayCallout   OverlayKind = "callout"
	OverlayArrow     OverlayKind = "arrow"
	OverlayClear     OverlayKind = "clear"
)

// OverlayPrimitive is a portable drawing instruction for the workbench or an
// optional native overlay client.
type OverlayPrimitive struct {
	Kind     OverlayKind      `json:"kind"`
	TargetID string           `json:"target_id,omitempty"`
	Bounds   *computer.Bounds `json:"bounds,omitempty"`
	Label    string           `json:"label,omitempty"`
	Color    string           `json:"color,omitempty"`
	Epoch    uint64           `json:"epoch"`
}

// PlannedAction represents a desktop action proposed in dry-run or guide mode
// (or awaiting approval) bound to a specific session epoch.
type PlannedAction struct {
	ActionID string           `json:"action_id"`
	Kind     string           `json:"kind"`
	Target   string           `json:"target,omitempty"`
	TargetID string           `json:"target_id,omitempty"`
	Text     string           `json:"text,omitempty"`
	Effect   string           `json:"effect,omitempty"`
	Epoch    uint64           `json:"epoch"`
	Bounds   *computer.Bounds `json:"bounds,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

// VoiceCommand represents a structured operator command extracted from a live
// voice turn (e.g., mode switch or action approval).
type VoiceCommand struct {
	Kind            string                 `json:"kind"` // "mode", "approve", "deny", "barge_in", "close"
	Mode            computer.ExecutionMode `json:"mode,omitempty"`
	ActionID        string                 `json:"action_id,omitempty"`
	Epoch           uint64                 `json:"epoch,omitempty"`
	HumanAuthorized bool                   `json:"human_authorized,omitempty"`
	Utterance       string                 `json:"utterance,omitempty"`
}

// SessionEvent is a versioned JSON control event emitted by the interactive
// session gateway.
type SessionEvent struct {
	Protocol   int                    `json:"protocol"`
	Type       string                 `json:"type"`
	SessionID  string                 `json:"session_id"`
	Epoch      uint64                 `json:"epoch"`
	Mode       computer.ExecutionMode `json:"mode"`
	Timestamp  string                 `json:"timestamp"`
	Action     *PlannedAction         `json:"action,omitempty"`
	Overlay    *OverlayPrimitive      `json:"overlay,omitempty"`
	Receipt    *computer.Receipt      `json:"receipt,omitempty"`
	Transcript string                 `json:"transcript,omitempty"`
	Command    *VoiceCommand          `json:"command,omitempty"`
	Reason     string                 `json:"reason,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

// PCM16AudioFrame carries raw little-endian signed 16-bit PCM audio samples
// alongside compact transport metadata.
type PCM16AudioFrame struct {
	Direction    AudioDirection
	SampleRateHz uint32
	Channels     uint8
	Epoch        uint64
	Data         []byte
}

// audioHeaderBytes = 1 (direction) + 4 (sample_rate) + 1 (channels) + 8 (epoch) = 14 bytes.
const audioHeaderBytes = 14

// SessionStreamFrame is one multiplexed frame on the versioned session stream.
type SessionStreamFrame struct {
	Type  SessionStreamFrameType
	Event *SessionEvent
	Audio *PCM16AudioFrame
}

// EncodeFrame writes a single multiplexed JSON control or binary PCM16 audio
// frame to w using a 5-byte framing header: [1-byte type][4-byte big-endian length][payload].
func EncodeFrame(w io.Writer, frame SessionStreamFrame) error {
	var payload []byte
	switch frame.Type {
	case FrameTypeJSONControl:
		if frame.Event == nil {
			return errors.New("json control frame requires event")
		}
		ev := *frame.Event
		if ev.Protocol == 0 {
			ev.Protocol = SessionProtocolVersion
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		payload = raw
	case FrameTypePCM16Audio:
		if frame.Audio == nil {
			return errors.New("pcm16 audio frame requires audio payload")
		}
		if len(frame.Audio.Data)%2 != 0 {
			return errors.New("pcm16 audio payload must have an even byte length")
		}
		if frame.Audio.Direction != AudioDirectionInput && frame.Audio.Direction != AudioDirectionOutput {
			return errors.New("invalid pcm16 audio direction")
		}
		sampleRate := frame.Audio.SampleRateHz
		if sampleRate == 0 {
			sampleRate = DefaultAudioSampleRateHz
		}
		channels := frame.Audio.Channels
		if channels == 0 {
			channels = 1
		}
		payload = make([]byte, audioHeaderBytes+len(frame.Audio.Data))
		payload[0] = byte(frame.Audio.Direction)
		binary.BigEndian.PutUint32(payload[1:5], sampleRate)
		payload[5] = channels
		binary.BigEndian.PutUint64(payload[6:14], frame.Audio.Epoch)
		copy(payload[audioHeaderBytes:], frame.Audio.Data)
	default:
		return fmt.Errorf("unsupported session frame type 0x%02x", byte(frame.Type))
	}
	if len(payload) > MaxSessionFrameBytes {
		return fmt.Errorf("session frame payload %d exceeds limit %d", len(payload), MaxSessionFrameBytes)
	}
	var hdr [5]byte
	hdr[0] = byte(frame.Type)
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// DecodeFrame reads one multiplexed JSON control or binary PCM16 audio frame from r.
func DecodeFrame(r io.Reader) (SessionStreamFrame, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return SessionStreamFrame{}, err
	}
	ft := SessionStreamFrameType(hdr[0])
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxSessionFrameBytes {
		return SessionStreamFrame{}, fmt.Errorf("session frame length %d exceeds limit %d", n, MaxSessionFrameBytes)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return SessionStreamFrame{}, err
	}
	switch ft {
	case FrameTypeJSONControl:
		var ev SessionEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			return SessionStreamFrame{}, fmt.Errorf("decode session control event: %w", err)
		}
		if ev.Protocol != SessionProtocolVersion {
			return SessionStreamFrame{}, fmt.Errorf("unsupported session protocol version %d", ev.Protocol)
		}
		return SessionStreamFrame{Type: ft, Event: &ev}, nil
	case FrameTypePCM16Audio:
		if len(payload) < audioHeaderBytes {
			return SessionStreamFrame{}, errors.New("truncated pcm16 audio header")
		}
		data := append([]byte(nil), payload[audioHeaderBytes:]...)
		if len(data)%2 != 0 {
			return SessionStreamFrame{}, errors.New("pcm16 audio payload must have an even byte length")
		}
		dir := AudioDirection(payload[0])
		if dir != AudioDirectionInput && dir != AudioDirectionOutput {
			return SessionStreamFrame{}, errors.New("invalid pcm16 audio direction")
		}
		audio := &PCM16AudioFrame{
			Direction:    dir,
			SampleRateHz: binary.BigEndian.Uint32(payload[1:5]),
			Channels:     payload[5],
			Epoch:        binary.BigEndian.Uint64(payload[6:14]),
			Data:         data,
		}
		return SessionStreamFrame{Type: ft, Audio: audio}, nil
	default:
		return SessionStreamFrame{}, fmt.Errorf("unsupported session frame type 0x%02x", byte(ft))
	}
}
