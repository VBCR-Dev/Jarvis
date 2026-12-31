package voice

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	defaultMaxWSMessageBytes = 16 << 20 // 16 MiB
	maxWSControlPayload      = 125

	wsHandshakeTimeout = 15 * time.Second
	wsWriteTimeout     = 10 * time.Second
	wsCloseTimeout     = time.Second
)

// wsCloseError reports a close frame from the peer.
type wsCloseError struct {
	Code   uint16 // 1005 when the frame carried none
	Reason string
}

func (e *wsCloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed by peer: code %d", e.Code)
	}
	return fmt.Sprintf("websocket closed by peer: code %d: %s", e.Code, e.Reason)
}

// clean reports a normal end of the conversation rather than a refusal.
func (e *wsCloseError) clean() bool { return e.Code == 1000 || e.Code == 1001 || e.Code == 1005 }

func parseWSClose(payload []byte) *wsCloseError {
	if len(payload) < 2 {
		return &wsCloseError{Code: 1005}
	}
	return &wsCloseError{Code: binary.BigEndian.Uint16(payload), Reason: strings.ToValidUTF8(string(payload[2:]), "?")}
}

// wsConn is a minimal, pure-stdlib RFC 6455 WebSocket connection used by the
// Gemini Live client and its mock server tests.
type wsConn struct {
	conn       net.Conn
	br         *bufio.Reader
	isClient   bool
	maxMessage int64
	writeMu    sync.Mutex
	closing    atomic.Bool
	closeOnce  sync.Once
	closed     chan struct{}
}

func dialWebSocket(ctx context.Context, rawURL string, headers http.Header, dialer *net.Dialer, tlsConfig *tls.Config) (*wsConn, *http.Response, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wsHandshakeTimeout)
		defer cancel()
	}
	for k, vals := range headers {
		if strings.ContainsAny(k, "\r\n: ") || strings.ContainsAny(strings.Join(vals, ""), "\r\n") {
			// The value may be a credential, so it is not named.
			return nil, nil, errors.New("websocket request header contains forbidden characters")
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, errors.New("invalid websocket url")
	}
	var isTLS bool
	switch strings.ToLower(u.Scheme) {
	case "ws":
		isTLS = false
	case "wss":
		isTLS = true
	default:
		return nil, nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	host := u.Host
	if host == "" {
		return nil, nil, errors.New("websocket url missing host")
	}
	addr := host
	if _, _, splitErr := net.SplitHostPort(addr); splitErr != nil {
		if isTLS {
			addr = net.JoinHostPort(u.Hostname(), "443")
		} else {
			addr = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 15 * time.Second}
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	conn := rawConn
	if isTLS {
		cfg := tlsConfig
		if cfg == nil {
			cfg = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
		} else {
			cfg = cfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = u.Hostname()
			}
		}
		tconn := tls.Client(rawConn, cfg)
		if err := tconn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, nil, err
		}
		conn = tconn
	}

	// A cancelled ctx must also end a handshake that is waiting on the peer.
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stopWatch()

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		switch strings.ToLower(k) {
		case "host", "upgrade", "connection", "sec-websocket-key", "sec-websocket-version":
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, resp, fmt.Errorf("websocket handshake failed: HTTP %d", resp.StatusCode)
	}
	expectedAccept := computeWSAccept(wsKey)
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != expectedAccept {
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, resp, fmt.Errorf("websocket handshake invalid accept key")
	}

	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") ||
		!headerHasToken(resp.Header.Values("Connection"), "upgrade") {
		_ = conn.Close()
		return nil, resp, errors.New("websocket handshake response did not upgrade the connection")
	}
	if !stopWatch() {
		_ = conn.Close()
		return nil, nil, ctx.Err()
	}

	return &wsConn{
		conn:       conn,
		br:         br,
		isClient:   true,
		maxMessage: defaultMaxWSMessageBytes,
		closed:     make(chan struct{}),
	}, resp, nil
}

func headerHasToken(values []string, token string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// upgradeWebSocket upgrades an incoming HTTP request to a server-side wsConn.
// Used by mock WebSocket tests to exercise the full RFC 6455 wire protocol.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "missing websocket upgrade", http.StatusBadRequest)
		return nil, errors.New("missing websocket upgrade header")
	}
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if wsKey == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key header")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return nil, errors.New("http.ResponseWriter does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	accept := computeWSAccept(wsKey)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &wsConn{
		conn:       conn,
		br:         rw.Reader,
		isClient:   false,
		maxMessage: defaultMaxWSMessageBytes,
		closed:     make(chan struct{}),
	}, nil
}

func computeWSAccept(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key+wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (c *wsConn) WriteText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

func (c *wsConn) WriteClose(code uint16, reason string) error {
	if len(reason) > maxWSControlPayload-2 {
		reason = reason[:maxWSControlPayload-2]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	return c.writeFrame(wsOpClose, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0F) // FIN=1
	n := len(payload)
	maskBit := byte(0)
	if c.isClient {
		maskBit = 0x80
	}
	idx := 2
	switch {
	case n < 126:
		header[1] = maskBit | byte(n)
	case n <= 65535:
		header[1] = maskBit | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		idx = 4
	default:
		header[1] = maskBit | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		idx = 10
	}

	var maskKey [4]byte
	if c.isClient {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(header[idx:idx+4], maskKey[:])
		idx += 4
	}

	frame := make([]byte, idx+n)
	copy(frame, header[:idx])
	copy(frame[idx:], payload)
	if c.isClient {
		for i := range payload {
			frame[idx+i] ^= maskKey[i%4]
		}
	}
	timeout := wsWriteTimeout
	if c.closing.Load() {
		timeout = wsCloseTimeout
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := c.conn.Write(frame); err != nil {
		// Part of the frame may be on the wire, so the stream cannot be reused.
		_ = c.Close()
		return err
	}
	return nil
}

func (c *wsConn) ReadMessage() (byte, []byte, error) {
	var msgOp byte
	var assembled []byte
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch opcode {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, payload)
			return wsOpClose, payload, parseWSClose(payload)
		case wsOpText, wsOpBinary:
			if msgOp != 0 {
				return 0, nil, errors.New("websocket protocol error: interleaved data frame")
			}
			msgOp = opcode
			assembled = append(assembled, payload...)
		case wsOpContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("websocket protocol error: unexpected continuation frame")
			}
			assembled = append(assembled, payload...)
		default:
			return 0, nil, fmt.Errorf("websocket protocol error: unknown opcode %d", opcode)
		}
		if int64(len(assembled)) > c.maxMessage {
			return 0, nil, errors.New("websocket message exceeds max size")
		}
		if fin {
			return msgOp, assembled, nil
		}
	}
}

func (c *wsConn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, errors.New("websocket protocol error: reserved bits set without an extension")
	}
	fin := hdr[0]&0x80 != 0
	opcode := hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	if masked == c.isClient {
		return false, 0, nil, errors.New("websocket protocol error: wrong masking for this side of the connection")
	}
	length := uint64(hdr[1] & 0x7F)
	if opcode >= wsOpClose && (!fin || length > maxWSControlPayload) {
		return false, 0, nil, errors.New("websocket protocol error: fragmented or oversized control frame")
	}
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	// Compared unsigned: a length above 2^63 would otherwise look negative.
	if length > uint64(c.maxMessage) {
		return false, 0, nil, errors.New("websocket frame exceeds max size")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}

// Shutdown sends a close frame and closes the connection. It never waits
// longer than wsCloseTimeout for a peer that stopped reading.
func (c *wsConn) Shutdown(code uint16, reason string) error {
	c.closing.Store(true)
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsCloseTimeout))
	_ = c.WriteClose(code, reason)
	return c.Close()
}

func (c *wsConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		err = c.conn.Close()
	})
	return err
}
