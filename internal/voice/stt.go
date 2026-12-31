package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Transcriber converts raw mono PCM16LE audio into text.
type Transcriber interface {
	Transcribe(ctx context.Context, pcm []byte, sampleRate int) (string, error)
}

// LoopbackSTTConfig configures a keyless loopback OpenAI-compatible STT client.
type LoopbackSTTConfig struct {
	// BaseURL must be a literal 127.0.0.1 or ::1 HTTP(S) URL with no embedded
	// credentials (e.g. "http://127.0.0.1:8000" or "http://[::1]:8000/v1/audio/transcriptions").
	BaseURL string
	// Model is sent as the multipart "model" field (defaults to "whisper-1").
	Model string
	// APIKey is optional; when empty, no Authorization header is sent (keyless local STT).
	APIKey string
	// Language is an optional ISO-639-1 language hint.
	Language string
	// Timeout bounds one transcription HTTP request (defaults to 60s).
	Timeout time.Duration
}

// LoopbackSTT transcribes PCM16LE audio using a local OpenAI-compatible
// `/v1/audio/transcriptions` server bound strictly to `127.0.0.1` or `::1`.
// It rejects hostnames (including `localhost`), embedded URL credentials,
// HTTP redirects, and environment proxies so raw audio never leaves the host.
type LoopbackSTT struct {
	endpoint string
	model    string
	apiKey   string
	language string
	client   *http.Client
}

// ValidateLoopbackEndpoint verifies that rawURL points strictly to literal
// 127.0.0.1 or ::1 over http or https, with no embedded userinfo credentials.
func ValidateLoopbackEndpoint(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("loopback STT endpoint URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid loopback STT URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("loopback STT scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("loopback STT URL must not contain embedded credentials")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("loopback STT URL missing host")
	}
	// Reject hostnames including "localhost" so DNS/hosts resolution can never
	// route raw audio off-machine.
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil, fmt.Errorf("loopback STT host %q must be literal 127.0.0.1 or ::1", host)
	}
	if !isStrictLoopbackAddr(addr) {
		return nil, fmt.Errorf("loopback STT host %q is not 127.0.0.1 or ::1", host)
	}
	return u, nil
}

func isStrictLoopbackAddr(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	if addr.Is4() {
		return addr == netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	if addr.Is6() && !addr.Is4In6() {
		return addr == netip.IPv6Loopback()
	}
	return false
}

// NewLoopbackSTT validates cfg and constructs a keyless loopback STT client.
func NewLoopbackSTT(cfg LoopbackSTTConfig) (*LoopbackSTT, error) {
	u, err := ValidateLoopbackEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	path := strings.TrimRight(u.Path, "/")
	switch {
	case path == "":
		u.Path = "/v1/audio/transcriptions"
	case strings.HasSuffix(path, "/audio/transcriptions"):
		u.Path = path
	case strings.HasSuffix(path, "/v1"):
		u.Path = path + "/audio/transcriptions"
	default:
		u.Path = path + "/v1/audio/transcriptions"
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = "whisper-1"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	baseDialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		// Explicitly disable environment proxies (HTTP_PROXY / HTTPS_PROXY / ALL_PROXY).
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			h, _, splitErr := net.SplitHostPort(address)
			if splitErr != nil {
				return nil, fmt.Errorf("loopback STT dial address invalid: %w", splitErr)
			}
			addr, parseErr := netip.ParseAddr(h)
			if parseErr != nil || !isStrictLoopbackAddr(addr) {
				return nil, fmt.Errorf("loopback STT refused non-loopback dial target %q", h)
			}
			return baseDialer.DialContext(ctx, network, address)
		},
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("loopback STT refuses HTTP redirects")
		},
	}

	return &LoopbackSTT{
		endpoint: u.String(),
		model:    model,
		apiKey:   strings.TrimSpace(cfg.APIKey),
		language: strings.TrimSpace(cfg.Language),
		client:   client,
	}, nil
}

// Endpoint returns the normalized loopback transcription URL.
func (s *LoopbackSTT) Endpoint() string { return s.endpoint }

// Transcribe encodes pcm as a mono WAV file and posts it to the configured
// loopback OpenAI-compatible transcription endpoint.
func (s *LoopbackSTT) Transcribe(ctx context.Context, pcm []byte, sampleRate int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(pcm) == 0 {
		return "", nil
	}
	if sampleRate <= 0 {
		sampleRate = TargetSampleRate
	}
	if err := ValidatePCM16LE(pcm, sampleRate); err != nil {
		return "", err
	}
	wav, err := EncodeWAV(pcm, sampleRate, 1)
	if err != nil {
		return "", err
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wav); err != nil {
		return "", err
	}
	if err := mw.WriteField("model", s.model); err != nil {
		return "", err
	}
	if s.language != "" {
		if err := mw.WriteField("language", s.language); err != nil {
			return "", err
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	const maxResponse = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("loopback STT HTTP %d: %q", resp.StatusCode, clip(raw, 200))
	}
	if len(raw) > maxResponse {
		return "", fmt.Errorf("loopback STT response is larger than %d bytes", maxResponse)
	}
	var decoded struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Text == nil {
		return "", errors.New("loopback STT response is not a JSON object with a text field")
	}
	return strings.TrimSpace(*decoded.Text), nil
}

func clip(raw []byte, n int) string {
	if len(raw) > n {
		raw = raw[:n]
	}
	return strings.ToValidUTF8(strings.TrimSpace(string(raw)), "")
}
