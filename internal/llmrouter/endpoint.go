package llmrouter

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ParseEndpoint accepts an absolute https URL, or http on loopback, with no
// credentials and no fragment. The error never repeats the URL, which could
// carry a key.
func ParseEndpoint(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("endpoint is not a valid URL")
	}
	switch {
	case u.User != nil:
		return nil, errors.New("endpoint must not carry credentials in the URL; use jarvis.key.set or key_env")
	case !u.IsAbs() || u.Hostname() == "":
		return nil, errors.New("endpoint must be an absolute http(s) URL with a host")
	case strings.Contains(raw, "#"):
		return nil, errors.New("endpoint must not contain a fragment")
	case u.Scheme == "https":
	case u.Scheme == "http" && IsLoopbackHost(u.Hostname()):
	case u.Scheme == "http":
		return nil, fmt.Errorf("plain http is only allowed on loopback (localhost, 127.0.0.0/8, ::1), not %s", u.Host)
	default:
		return nil, errors.New("endpoint scheme must be https (or http on loopback)")
	}
	return u, nil
}

// IsLoopbackHost is true for "localhost" and loopback IP literals only. It
// never resolves a name, so "127.0.0.1.example.com" and 0.0.0.0 are not.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackEndpoint is IsLoopbackHost for a whole URL.
func IsLoopbackEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && IsLoopbackHost(u.Hostname())
}

func hostPort(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return strings.ToLower(net.JoinHostPort(u.Hostname(), port))
}

// canonicalHost reports whether endpoint is provider's own https host.
func canonicalHost(provider, endpoint string) bool {
	own := specs[provider].endpoint
	return strings.HasPrefix(own, "https://") && strings.HasPrefix(strings.ToLower(endpoint), "https://") && hostPort(own) == hostPort(endpoint)
}

func isBedrockHost(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") &&
		(strings.HasPrefix(host, "bedrock-runtime.") || strings.HasPrefix(host, "bedrock-runtime-fips.")) &&
		(strings.HasSuffix(host, ".amazonaws.com") || strings.HasSuffix(host, ".amazonaws.com.cn"))
}
