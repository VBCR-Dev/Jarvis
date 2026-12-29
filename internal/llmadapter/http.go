package llmadapter

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const (
	// LocalReadTimeout is the extended read/header timeout applied to local and
	// loopback model servers (Ollama, LM Studio, vLLM, local OpenAI-compatible).
	LocalReadTimeout = 300 * time.Second
	// CloudReadTimeout is the default response-header timeout for cloud APIs.
	CloudReadTimeout = 90 * time.Second
)

// IsLoopbackURL reports whether rawURL addresses a loopback host
// (127.0.0.1, localhost, ::1, 0.0.0.0, or any IP where ip.IsLoopback() is true).
func IsLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// NewHTTPTransport builds a standard net/http.Transport for baseURL.
// Loopback hosts bypass system HTTP_PROXY/HTTPS_PROXY/ALL_PROXY settings
// (Proxy: nil) and use the extended LocalReadTimeout so local servers work
// without NO_PROXY workarounds.
func NewHTTPTransport(baseURL string, forceLocal bool) *http.Transport {
	local := forceLocal || IsLoopbackURL(baseURL)
	if local {
		return &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: LocalReadTimeout,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
		}
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: CloudReadTimeout,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
}

// NewHTTPClient builds a standard net/http.Client configured for baseURL.
func NewHTTPClient(baseURL string, forceLocal bool) *http.Client {
	return &http.Client{
		Transport: NewHTTPTransport(baseURL, forceLocal),
	}
}

// NewTransportClient builds a Manvi transport.Client backed by NewHTTPClient so
// every outbound request participates in budget.Provider's AttemptGate while
// honoring loopback proxy bypass and the 300s local read timeout.
func NewTransportClient(provider, baseURL string, headerFn func() (http.Header, error), forceLocal bool, httpClient *http.Client) *transport.Client {
	local := forceLocal || IsLoopbackURL(baseURL)
	client := transport.New(provider, baseURL, headerFn)
	if httpClient != nil {
		client.HTTP = httpClient
	} else {
		client.HTTP = NewHTTPClient(baseURL, local)
	}
	if local {
		client.ResponseHeaderTimeout = LocalReadTimeout
		client.NoRetryHeaderTimeout = true
	} else {
		client.ResponseHeaderTimeout = CloudReadTimeout
	}
	return client
}

type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// ScrubError scrubs any configured secrets from err's message using scrub.
func ScrubError(err error, scrub func(string) string) error {
	if err == nil || scrub == nil {
		return err
	}
	orig := err.Error()
	cleaned := scrub(orig)
	if cleaned == orig {
		return err
	}
	var tErr *transport.Error
	if errors.As(err, &tErr) {
		cp := *tErr
		cp.Body = scrub(cp.Body)
		if cp.Err != nil {
			cp.Err = ScrubError(cp.Err, scrub)
		}
		return &cp
	}
	return &scrubbedError{msg: cleaned, err: err}
}
