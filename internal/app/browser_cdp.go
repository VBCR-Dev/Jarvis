package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxCDPFrameBytes = 16 << 20

// ValidateLoopbackEndpoint ensures a CDP or WebDriver BiDi debugging URL only
// targets the local loopback interface (localhost, 127.0.0.0/8, or ::1).
func ValidateLoopbackEndpoint(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return errors.New("browser debug endpoint is empty")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid browser debug endpoint: %w", err)
	}
	switch u.Scheme {
	case "ws", "wss", "http", "https":
	default:
		return fmt.Errorf("unsupported browser debug endpoint scheme %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("browser debug endpoint must not contain userinfo")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("browser debug endpoint missing host")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("browser debug endpoint host %q is not a loopback address", host)
	}
	return nil
}

// loopbackWSConn is a minimal RFC 6455 text WebSocket client restricted to
// loopback endpoints so CDP and WebDriver BiDi run with zero external deps.
type loopbackWSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
	rmu  sync.Mutex
}

func dialLoopbackWS(ctx context.Context, rawURL string) (*loopbackWSConn, error) {
	if err := ValidateLoopbackEndpoint(rawURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("loopback websocket requires ws:// scheme, got %q", u.Scheme)
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "80")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqPath, u.Host, key,
	)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := io.WriteString(conn, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade rejected: %s", resp.Status)
	}
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	wantAccept := base64.StdEncoding.EncodeToString(h[:])
	if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
		_ = conn.Close()
		return nil, errors.New("websocket accept header mismatch")
	}
	_ = conn.SetDeadline(time.Time{})
	return &loopbackWSConn{conn: conn, br: br}, nil
}

func (c *loopbackWSConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	idx := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4

	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr[:idx]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func (c *loopbackWSConn) readText() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	var msg bytes.Buffer
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0f
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7f)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > maxCDPFrameBytes || uint64(msg.Len())+plen > maxCDPFrameBytes {
			return nil, errors.New("websocket frame exceeds maximum size")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, plen)
		if plen > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		switch opcode {
		case 0x8: // close
			return nil, io.EOF
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2, 0x0:
			msg.Write(payload)
			if fin {
				return msg.Bytes(), nil
			}
		}
	}
}

func (c *loopbackWSConn) close() error {
	_ = c.writeFrame(0x8, nil)
	return c.conn.Close()
}

// shadowHookScript mirrors vani/extension/src/shadow-hook.ts: it captures
// closed shadow roots in a closure-private WeakMap without exposing them on
// Element instances, enabling closed Shadow DOM piercing in headless Chromium
// without installing any browser extension.
const shadowHookScript = `(() => {
  if (globalThis.__jarvisShadowInstalled) return;
  const roots = new WeakMap();
  const orig = Element.prototype.attachShadow;
  if (typeof orig === "function") {
    try {
      Element.prototype.attachShadow = function(init) {
        const sr = orig.call(this, init);
        if (sr) roots.set(this, sr);
        return sr;
      };
    } catch (_) {}
  }
  const trackedWrites = new Map();
  Object.defineProperty(globalThis, "__jarvisShadowInstalled", { value: true, enumerable: false });
  Object.defineProperty(globalThis, "__jarvisShadowRootOf", {
    value: (el) => {
      if (!el || typeof el !== "object") return null;
      if (el.shadowRoot) return el.shadowRoot;
      return roots.get(el) || null;
    },
    enumerable: false,
  });
  Object.defineProperty(globalThis, "__jarvisTrackedWrites", {
    value: trackedWrites,
    enumerable: false,
  });
})();`

// CDPBrowserAdapter implements BrowserDOMAdapter over loopback-only Chrome
// DevTools Protocol (CDP) or WebDriver BiDi for managed/headless Chromium.
type CDPBrowserAdapter struct {
	transport BrowserTransportKind
	ws        *loopbackWSConn
	nextID    atomic.Int64
	callMu    sync.Mutex
	cmd       *exec.Cmd
	userData  string
	bidiCtx   string
}

// NewCDPBrowserAdapter connects to an existing loopback CDP WebSocket endpoint
// and installs the closed-Shadow-DOM piercing hook for subsequent navigations.
func NewCDPBrowserAdapter(ctx context.Context, wsURL string) (*CDPBrowserAdapter, error) {
	if err := ValidateLoopbackEndpoint(wsURL); err != nil {
		return nil, err
	}
	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	a := &CDPBrowserAdapter{
		transport: TransportCDP,
		ws:        ws,
	}
	if _, err := a.cdpCall(ctx, "Page.enable", nil); err != nil {
		_ = ws.close()
		return nil, err
	}
	if _, err := a.cdpCall(ctx, "Runtime.enable", nil); err != nil {
		_ = ws.close()
		return nil, err
	}
	if _, err := a.cdpCall(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": shadowHookScript,
	}); err != nil {
		_ = ws.close()
		return nil, err
	}
	_, _ = a.evalJSON(ctx, shadowHookScript)
	return a, nil
}

// NewBiDiBrowserAdapter connects to a loopback WebDriver BiDi WebSocket endpoint
// and maps DOM piercing, frame enumeration, and readback onto BrowserDOMAdapter.
func NewBiDiBrowserAdapter(ctx context.Context, wsURL, browsingContext string) (*CDPBrowserAdapter, error) {
	if err := ValidateLoopbackEndpoint(wsURL); err != nil {
		return nil, err
	}
	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	return &CDPBrowserAdapter{
		transport: TransportBiDi,
		ws:        ws,
		bidiCtx:   browsingContext,
	}, nil
}

// LaunchHeadlessChromiumCDP starts a managed headless Chromium process with
// zero browser extensions installed, bound strictly to 127.0.0.1, and returns
// a connected CDPBrowserAdapter.
func LaunchHeadlessChromiumCDP(ctx context.Context, chromeBinary string) (*CDPBrowserAdapter, error) {
	if chromeBinary == "" {
		for _, candidate := range []string{
			"/usr/bin/google-chrome",
			"/usr/bin/google-chrome-stable",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
		} {
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				chromeBinary = candidate
				break
			}
		}
	}
	if chromeBinary == "" {
		return nil, errors.New("headless chromium binary not found")
	}
	userData, err := os.MkdirTemp("", "jarvis-cdp-*")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(
		chromeBinary,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-extensions",
		"--disable-default-apps",
		"--disable-sync",
		"--no-first-run",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir="+userData,
		"about:blank",
	)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userData)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userData)
		return nil, err
	}

	wsCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if idx := strings.Index(line, "DevTools listening on "); idx >= 0 {
				wsURL := strings.TrimSpace(line[idx+len("DevTools listening on "):])
				select {
				case wsCh <- wsURL:
				default:
				}
			}
		}
	}()

	var browserWS string
	select {
	case browserWS = <-wsCh:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, errors.New("timed out waiting for headless Chromium DevTools endpoint")
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, ctx.Err()
	}

	if err := ValidateLoopbackEndpoint(browserWS); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, err
	}
	u, err := url.Parse(browserWS)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, err
	}
	pageWS, err := discoverPageWS(ctx, "http://"+u.Host+"/json")
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, err
	}
	adapter, err := NewCDPBrowserAdapter(ctx, pageWS)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(userData)
		return nil, err
	}
	adapter.cmd = cmd
	adapter.userData = userData
	return adapter, nil
}

func discoverPageWS(ctx context.Context, listURL string) (string, error) {
	if err := ValidateLoopbackEndpoint(listURL); err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for range 20 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err == nil {
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			decErr := json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
			if decErr == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", errors.New("no page target found on headless Chromium")
}

func (a *CDPBrowserAdapter) Transport() BrowserTransportKind { return a.transport }

func (a *CDPBrowserAdapter) cdpCall(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	a.callMu.Lock()
	defer a.callMu.Unlock()
	id := a.nextID.Add(1)
	req := map[string]any{
		"id":     id,
		"method": method,
	}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = a.ws.conn.SetDeadline(deadline)
		defer func() { _ = a.ws.conn.SetDeadline(time.Time{}) }()
	}
	if err := a.ws.writeFrame(0x1, raw); err != nil {
		return nil, err
	}
	for {
		frame, err := a.ws.readText()
		if err != nil {
			return nil, err
		}
		var env struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(frame, &env); err != nil {
			continue
		}
		if env.ID != id {
			// Skip asynchronous CDP/BiDi events.
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("%s error %d: %s", a.transport, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

func (a *CDPBrowserAdapter) evalJSON(ctx context.Context, expr string) (json.RawMessage, error) {
	if a.transport == TransportBiDi {
		res, err := a.cdpCall(ctx, "script.evaluate", map[string]any{
			"expression":      expr,
			"target":          map[string]any{"context": a.bidiCtx},
			"awaitPromise":    true,
			"resultOwnership": "none",
		})
		if err != nil {
			return nil, err
		}
		var bidiResp struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if err := json.Unmarshal(res, &bidiResp); err != nil {
			return nil, err
		}
		return json.RawMessage(bidiResp.Result.Value), nil
	}

	res, err := a.cdpCall(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}
	var cdpResp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &cdpResp); err != nil {
		return nil, err
	}
	if cdpResp.ExceptionDetails != nil {
		return nil, fmt.Errorf("cdp evaluation exception: %s", cdpResp.ExceptionDetails.Text)
	}
	return cdpResp.Result.Value, nil
}

// Navigate navigates the headless Chromium page and waits for readyState.
func (a *CDPBrowserAdapter) Navigate(ctx context.Context, targetURL string) error {
	if a.transport == TransportBiDi {
		_, err := a.cdpCall(ctx, "browsingContext.navigate", map[string]any{
			"context": a.bidiCtx,
			"url":     targetURL,
			"wait":    "complete",
		})
		return err
	}
	if _, err := a.cdpCall(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return err
	}
	for range 50 {
		raw, err := a.evalJSON(ctx, `({ ready: document.readyState, href: location.href })`)
		if err == nil {
			var state struct {
				Ready string `json:"ready"`
				Href  string `json:"href"`
			}
			if json.Unmarshal(raw, &state) == nil &&
				(state.Ready == "interactive" || state.Ready == "complete") &&
				state.Href == targetURL {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// CaptureScreenshot returns PNG bytes of the current page for qualification evidence.
func (a *CDPBrowserAdapter) CaptureScreenshot(ctx context.Context) ([]byte, error) {
	res, err := a.cdpCall(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data)
}

func (a *CDPBrowserAdapter) CurrentURL(ctx context.Context) (string, error) {
	raw, err := a.evalJSON(ctx, `location.href`)
	if err != nil {
		return "", err
	}
	var href string
	if err := json.Unmarshal(raw, &href); err != nil {
		return "", err
	}
	return href, nil
}

func (a *CDPBrowserAdapter) CurrentOrigin(ctx context.Context) (string, error) {
	u, err := a.CurrentURL(ctx)
	if err != nil {
		return "", err
	}
	return CanonicalOrigin(u)
}

func (a *CDPBrowserAdapter) QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	req.Budget = req.Budget.Clamped()
	payload, err := json.Marshal(req)
	if err != nil {
		return DOMQueryResult{}, err
	}
	expr := fmt.Sprintf(`((req) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== req.expected_origin) {
    return { origin, url, nodes: [], scanned_nodes: 0, truncated: false, halt_reason: "origin_changed" };
  }
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const maxDepth = Math.min(4, Math.max(1, req.budget.max_depth || 4));
  const maxNodes = Math.min(15000, Math.max(1, req.budget.max_nodes || 15000));
  const maxMs = Math.min(200, Math.max(1, req.budget.max_ms || 200));
  const t0 = performance.now();
  let scanned = 0;
  let truncated = false;
  const found = [];

  const elName = (el) => el.getAttribute("aria-label") || el.getAttribute("name") || el.getAttribute("placeholder") || el.getAttribute("id") || (el.textContent || "").trim().slice(0, 80);
  const matchesFilters = (el, sel) => {
    if (sel.role) {
      const r = el.getAttribute("role") || el.localName;
      if (r !== sel.role) return false;
    }
    if (sel.identifier) {
      const id = el.getAttribute("id") || el.getAttribute("data-automation-id") || "";
      if (id !== sel.identifier) return false;
    }
    if (sel.name && elName(el) !== sel.name) return false;
    return true;
  };

  const sel = req.selector || {};
  const css = sel.css_selector || "*";
  if (Array.isArray(sel.shadow_path) && sel.shadow_path.length > 0) {
    let roots = [{ node: document, depth: 0, closed: false }];
    for (const hostSel of sel.shadow_path) {
      const next = [];
      for (const r of roots) {
        if (scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; break; }
        for (const host of r.node.querySelectorAll(hostSel)) {
          if (++scanned > maxNodes) { truncated = true; break; }
          const sr = shadowOf(host);
          if (sr) next.push({ node: sr, depth: r.depth + 1, closed: r.closed || !host.shadowRoot });
        }
      }
      roots = next;
    }
    for (const r of roots) {
      for (const el of r.node.querySelectorAll(css)) {
        if (++scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; break; }
        if (matchesFilters(el, sel)) found.push({ el, depth: r.depth, closed: r.closed });
      }
    }
  } else {
    const seen = new Set();
    const visit = (root, depth, closed) => {
      if (truncated || seen.has(root) || depth > maxDepth) return;
      seen.add(root);
      let matches = [];
      try { matches = Array.from(root.querySelectorAll(css)); } catch (_) {}
      for (const el of matches) {
        if (++scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; return; }
        if (matchesFilters(el, sel)) found.push({ el, depth, closed });
      }
      if (depth >= maxDepth) return;
      for (const el of root.querySelectorAll("*")) {
        if (++scanned > maxNodes || ((scanned & 255) === 0 && performance.now() - t0 > maxMs)) { truncated = true; return; }
        const sr = shadowOf(el);
        if (sr) visit(sr, depth + 1, closed || !el.shadowRoot);
      }
    };
    visit(document, 0, false);
  }

  const nodes = found.map((item, idx) => {
    const el = item.el;
    const tag = (el.localName || el.tagName || "").toLowerCase();
    const editable = ((tag === "input" || tag === "textarea" || tag === "select") && !el.disabled && !el.readOnly) || Boolean(el.isContentEditable);
    const val = typeof el.value === "string" ? el.value : (el.isContentEditable ? (el.textContent || "") : undefined);
    const node = {
      id: el.id || ("node-0-" + idx),
      tag,
      role: el.getAttribute("role") || tag,
      name: elName(el),
      shadow_depth: item.depth,
      in_closed_shadow: item.closed,
      frame_id: 0,
      frame_origin: origin,
      editable,
      disabled: Boolean(el.disabled),
    };
    if (val !== undefined) node.value = val;
    return node;
  });
  return { origin, url, nodes, scanned_nodes: scanned, truncated };
})(%s)`, string(payload))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return DOMQueryResult{}, err
	}
	var out DOMQueryResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return DOMQueryResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	req.Budget = req.Budget.Clamped()
	payload, err := json.Marshal(req)
	if err != nil {
		return DOMWriteResult{}, err
	}
	expr := fmt.Sprintf(`((req) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== req.expected_origin) {
    return { origin, url, written: false, readback_held: false, halt_reason: "origin_changed" };
  }
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const maxDepth = Math.min(4, Math.max(1, req.budget.max_depth || 4));
  const maxNodes = Math.min(15000, Math.max(1, req.budget.max_nodes || 15000));
  const sel = req.selector || {};
  const css = sel.css_selector || "*";
  const found = [];
  let scanned = 0;

  if (Array.isArray(sel.shadow_path) && sel.shadow_path.length > 0) {
    let roots = [document];
    for (const hostSel of sel.shadow_path) {
      const next = [];
      for (const r of roots) {
        for (const host of r.querySelectorAll(hostSel)) {
          const sr = shadowOf(host);
          if (sr) next.push(sr);
        }
      }
      roots = next;
    }
    for (const r of roots) {
      for (const el of r.querySelectorAll(css)) found.push(el);
    }
  } else {
    const seen = new Set();
    const visit = (root, depth) => {
      if (seen.has(root) || depth > maxDepth || scanned > maxNodes) return;
      seen.add(root);
      for (const el of root.querySelectorAll(css)) found.push(el);
      if (depth >= maxDepth) return;
      for (const el of root.querySelectorAll("*")) {
        if (++scanned > maxNodes) return;
        const sr = shadowOf(el);
        if (sr) visit(sr, depth + 1);
      }
    };
    visit(document, 0);
  }

  if (found.length !== 1) {
    return { origin, url, written: false, readback_held: false, halt_reason: "fill_error" };
  }
  const el = found[0];
  const tag = (el.localName || el.tagName || "").toLowerCase();
  const editable = ((tag === "input" || tag === "textarea" || tag === "select") && !el.disabled && !el.readOnly) || Boolean(el.isContentEditable);
  if (!editable) {
    return { origin, url, written: false, readback_held: false, halt_reason: "fill_error" };
  }
  const proto = tag === "textarea" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  const desc = Object.getOwnPropertyDescriptor(proto, "value");
  if (desc && typeof desc.set === "function" && !el.isContentEditable) {
    desc.set.call(el, req.value);
  } else if ("value" in el && !el.isContentEditable) {
    el.value = req.value;
  } else if (el.isContentEditable) {
    el.textContent = req.value;
  }
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));

  const label = el.getAttribute("aria-label") || el.getAttribute("name") || el.id || css;
  const actual = typeof el.value === "string" ? el.value : (el.textContent || "");
  if (globalThis.__jarvisTrackedWrites) {
    globalThis.__jarvisTrackedWrites.set(el, { label, expected: req.value });
  }
  const held = !req.verify_readback || actual === req.value;
  const out = {
    origin,
    url,
    written: true,
    readback_held: held,
    checks: [{ label, held, expected_value: req.value, actual_value: actual }],
  };
  if (!held) out.halt_reason = "fill_error";
  return out;
})(%s)`, string(payload))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return DOMWriteResult{}, err
	}
	var out DOMWriteResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return DOMWriteResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error) {
	originJSON, err := json.Marshal(expectedOrigin)
	if err != nil {
		return ReadbackResult{}, err
	}
	expr := fmt.Sprintf(`((expectedOrigin) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== expectedOrigin) {
    return { origin, url, all_held: false, checks: [], halt_reason: "origin_changed" };
  }
  const checks = [];
  const tracked = globalThis.__jarvisTrackedWrites;
  if (tracked && typeof tracked.forEach === "function") {
    tracked.forEach((meta, el) => {
      const actual = typeof el.value === "string" ? el.value : (el.textContent || "");
      checks.push({
        label: meta.label,
        held: actual === meta.expected,
        expected_value: meta.expected,
        actual_value: actual,
      });
    });
  }
  const allHeld = checks.every(c => c.held);
  const out = { origin, url, all_held: allHeld, checks };
  if (!allHeld) out.halt_reason = "fill_error";
  return out;
})(%s)`, string(originJSON))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return ReadbackResult{}, err
	}
	var out ReadbackResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return ReadbackResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error) {
	originJSON, err := json.Marshal(expectedOrigin)
	if err != nil {
		return FlowStateSnapshot{}, err
	}
	expr := fmt.Sprintf(`((expectedOrigin) => {
  const origin = location.origin;
  const url = location.href;
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const roots = [];
  const seen = new Set();
  let scanned = 0;
  const visit = (root, depth) => {
    if (seen.has(root) || depth > 4 || scanned > 15000) return;
    seen.add(root);
    roots.push(root);
    if (depth >= 4) return;
    for (const el of root.querySelectorAll("*")) {
      if (++scanned > 15000) return;
      const sr = shadowOf(el);
      if (sr) visit(sr, depth + 1);
    }
  };
  visit(document, 0);

  let hasFinalSubmit = false;
  let advanceCount = 0;
  let advanceLabel = "";
  let authGate = "";
  let validationError = "";
  let hasFields = false;
  for (const r of roots) {
    if (r.querySelector("input, textarea, select")) hasFields = true;
    for (const btn of r.querySelectorAll("button, input[type='submit']")) {
      if (btn.disabled) continue;
      const txt = (btn.textContent || btn.value || btn.getAttribute("aria-label") || "").trim().toLowerCase();
      if (/^submit(\s+application|\s+order|\s+form)?$/.test(txt) || btn.getAttribute("data-final-submit") === "true") {
        hasFinalSubmit = true;
      } else if (/^(next|continue|save and continue)$/.test(txt)) {
        advanceCount++;
        advanceLabel = (btn.textContent || btn.value || "Next").trim();
      }
    }
    if (!authGate && r.querySelector("[data-captcha], .g-recaptcha, iframe[src*='captcha'], [data-mfa]")) {
      authGate = r.querySelector("[data-mfa]") ? "mfa" : "captcha";
    }
    if (!validationError) {
      const errEl = r.querySelector("[role='alert'], .validation-error");
      if (errEl && (errEl.textContent || "").trim()) {
        validationError = (errEl.textContent || "").trim().slice(0, 120);
      }
    }
  }

  const frame = {
    frame_id: 0,
    origin,
    missed_count: 0,
    file_missing: false,
    validation_error: validationError || undefined,
    auth_gate: authGate || undefined,
    has_final_submit: hasFinalSubmit,
    advance_count: advanceCount,
    advance_label: advanceLabel || undefined,
    step_signature: url.slice(0, 512),
    has_fields: hasFields,
  };
  let haltReason = "";
  let haltDetail = "";
  if (origin !== expectedOrigin) {
    haltReason = "origin_changed";
    haltDetail = "Stopped: tab navigated to a different site.";
  } else if (authGate) {
    haltReason = "mfa_or_captcha";
    haltDetail = "Stopped: verification or CAPTCHA requires manual action.";
  } else if (validationError) {
    haltReason = "validation_error";
    haltDetail = "Stopped: " + validationError;
  } else if (hasFinalSubmit) {
    haltReason = "final_submit";
    haltDetail = "Reached final Submit step. Review and submit manually.";
  }
  return {
    transport: "cdp",
    origin,
    url,
    step_count: 0,
    max_steps: 12,
    frames: [frame],
    halt_reason: haltReason || undefined,
    halt_detail: haltDetail || undefined,
  };
})(%s)`, string(originJSON))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return FlowStateSnapshot{}, err
	}
	var out FlowStateSnapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		return FlowStateSnapshot{}, err
	}
	out.Transport = a.transport
	return out, nil
}

func (a *CDPBrowserAdapter) Close() error {
	var err error
	if a.ws != nil {
		err = a.ws.close()
	}
	if a.cmd != nil && a.cmd.Process != nil {
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
	}
	if a.userData != "" {
		_ = os.RemoveAll(a.userData)
	}
	return err
}
