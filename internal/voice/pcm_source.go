package voice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	pcmChunk         = 100 * time.Millisecond
	pcmTrailingQuiet = time.Second
)

// PCMReaderSource streams raw mono PCM16LE from a reader at real-time pace. At
// the end of the input it sends one second of silence, so the server's voice
// activity detection sees the utterance finish, and then reports io.EOF.
type PCMReaderSource struct {
	r      io.Reader
	rate   int
	bytes  int // per chunk
	chunks chan pcmRead
	next   time.Time
	quiet  int // silent chunks still to send; -1 before the input ends
}

type pcmRead struct {
	data []byte
	err  error
}

// NewPCMReaderSource validates the rate and wraps r.
func NewPCMReaderSource(r io.Reader, sampleRate int) (*PCMReaderSource, error) {
	if err := ValidatePCM16LE(nil, sampleRate); err != nil {
		return nil, err
	}
	return &PCMReaderSource{r: r, rate: sampleRate, bytes: 2 * int(int64(sampleRate)*int64(pcmChunk)/int64(time.Second)), quiet: -1}, nil
}

// NextChunk implements AudioSource. It must be called from one goroutine.
func (s *PCMReaderSource) NextChunk(ctx context.Context) ([]byte, int, error) {
	if s.chunks == nil {
		s.chunks = make(chan pcmRead)
		// A read from a terminal or a pipe cannot be cancelled, so it stays off
		// the caller's goroutine and never holds up teardown.
		go s.read(ctx)
	}
	data := make([]byte, s.bytes) // silence
	if s.quiet < 0 {
		select {
		case c, ok := <-s.chunks:
			switch {
			case !ok:
				s.quiet = int(pcmTrailingQuiet / pcmChunk)
			case c.err != nil:
				return nil, 0, c.err
			default:
				data = c.data
			}
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	if s.quiet == 0 {
		return nil, 0, io.EOF
	}
	if s.quiet > 0 {
		s.quiet--
	}
	if now := time.Now(); s.next.Before(now) {
		s.next = now
	} else {
		timer := time.NewTimer(s.next.Sub(now))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	s.next = s.next.Add(pcmChunk)
	return data, s.rate, nil
}

func (s *PCMReaderSource) read(ctx context.Context) {
	defer close(s.chunks)
	send := func(c pcmRead) bool {
		select {
		case s.chunks <- c:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		buf := make([]byte, s.bytes)
		n, err := io.ReadFull(s.r, buf)
		if n%2 != 0 && (err == nil || errors.Is(err, io.ErrUnexpectedEOF)) {
			send(pcmRead{err: errors.New("audio input ends in the middle of a 16-bit sample")})
			return
		}
		if n > 0 && !send(pcmRead{data: buf[:n]}) {
			return
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return
		default:
			send(pcmRead{err: fmt.Errorf("read audio input: %w", err)})
			return
		}
	}
}
