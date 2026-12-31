package qualifybridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// Host is the minimal surface of *app.App required by the loopback operator bridge.
type Host interface {
	Get(id string) (app.RunView, error)
	ListRuns() app.RunList
	Control(ctx context.Context, id string, c computer.Control) error
	Takeover(ctx context.Context, id string) error
	Handback(ctx context.Context, id string) error
	ActHuman(ctx context.Context, id, spec string) error
}

// Options configures a loopback qualification operator bridge.
type Options struct {
	RunID            string
	Expected         ExpectedForm
	SensitiveTargets []computer.Selector
	Watched          []string
	Getenv           func(string) string
}

// ControlInfo describes one enabled control from the masked accessibility tree.
type ControlInfo struct {
	ID       string           `json:"id"`
	Role     string           `json:"role"`
	Name     string           `json:"name"`
	Value    *string          `json:"value,omitempty"`
	Editable bool             `json:"editable"`
	Bounds   *computer.Bounds `json:"bounds,omitempty"`
}

// SessionSnapshot is served by GET /api/session.
type SessionSnapshot struct {
	RunID           string                         `json:"run_id"`
	SessionID       string                         `json:"session_id"`
	Epoch           uint64                         `json:"epoch"`
	Phase           workflow.Phase                 `json:"phase"`
	Controller      string                         `json:"controller,omitempty"`
	Finished        bool                           `json:"finished"`
	Reason          string                         `json:"reason,omitempty"`
	PendingActionID string                         `json:"pending_action_id,omitempty"`
	Expected        ExpectedForm                   `json:"expected"`
	Interventions   []computer.InterventionRequest `json:"interventions,omitempty"`
	Approval        *ApprovalPrompt                `json:"approval,omitempty"`
	ApprovalError   string                         `json:"approval_error,omitempty"`
	Controls        []ControlInfo                  `json:"controls"`
	Observation     *computer.Observation          `json:"observation,omitempty"`
}

// ControlRequest is submitted to POST /api/control.
type ControlRequest struct {
	Kind          string `json:"kind"`
	RunID         string `json:"run_id"`
	Epoch         uint64 `json:"epoch"`
	ActionID      string `json:"action_id,omitempty"`
	ObservationID string `json:"observation_id,omitempty"`
	Digest        string `json:"digest,omitempty"`
	TargetID      string `json:"target_id,omitempty"`
	ActionKind    string `json:"action_kind,omitempty"`
	Text          string `json:"text,omitempty"`
}

type trialDecision struct {
	granted []string
	denied  bool
}

// Server exposes a loopback-only, bearer-token authenticated workbench operator
// endpoint for interactive qualification sessions.
type Server struct {
	host             Host
	token            string
	getenv           func(string) string
	sensitiveTargets []computer.Selector
	watched          []string

	listener net.Listener
	httpSrv  *http.Server

	mu       sync.Mutex
	runID    string
	expected ExpectedForm
	events   chan struct{}

	// decisionMu is held while a decision is being delivered, which can take the
	// run seconds. mu is not, so the page can still show the run meanwhile.
	decisionMu sync.Mutex
	decisions  map[string]*trialDecision
}

// New starts a loopback-only qualification operator bridge bound strictly to 127.0.0.1.
func New(host Host, opts Options) (*Server, error) {
	if host == nil {
		return nil, errors.New("qualify bridge requires a host")
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if mode := getenv("JARVIS_AGENT_MODE"); mode != "" {
		return nil, fmt.Errorf("qualify bridge refuses to start with JARVIS_AGENT_MODE=%q set", mode)
	}
	var tokenBytes [32]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return nil, fmt.Errorf("generate bridge token: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1: %w", err)
	}
	s := &Server{
		host:             host,
		token:            hex.EncodeToString(tokenBytes[:]),
		getenv:           getenv,
		sensitiveTargets: append([]computer.Selector(nil), opts.SensitiveTargets...),
		watched:          append([]string(nil), opts.Watched...),
		listener:         ln,
		runID:            opts.RunID,
		expected:         opts.Expected,
		decisions:        map[string]*trialDecision{},
		events:           make(chan struct{}, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleUI)
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/api/control", s.handleControl)
	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// Addr returns the bound loopback host:port.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// URL returns the base loopback HTTP URL (without token).
func (s *Server) URL() string { return "http://" + s.Addr() }

// Token returns the random bearer token. It is valid until Close.
func (s *Server) Token() string { return s.token }

// Events returns a channel signaled whenever an operator submits a control.
func (s *Server) Events() <-chan struct{} { return s.events }

// SetTrial pins the active qualification trial identity and expected form.
func (s *Server) SetTrial(runID string, expected ExpectedForm) {
	s.mu.Lock()
	s.runID = runID
	s.expected = expected
	s.mu.Unlock()
}

// TrialDecisions returns a snapshot of approvals granted and denial status for runID.
func (s *Server) TrialDecisions(runID string) (granted []string, denied bool) {
	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()
	d := s.decisions[runID]
	if d == nil {
		return nil, false
	}
	return append([]string(nil), d.granted...), d.denied
}

// Close shuts down the loopback bridge server.
func (s *Server) Close(ctx context.Context) error {
	if s == nil || s.httpSrv == nil {
		return nil
	}
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		// A request that outlives ctx must not keep the endpoint open.
		return errors.Join(err, s.httpSrv.Close())
	}
	return nil
}

// decide sends one approve or deny and records it under decisionMu, so TrialDecisions
// cannot return between the two and miss a decision the run already acted on.
func (s *Server) decide(runID string, send func() error, record func(*trialDecision)) error {
	s.decisionMu.Lock()
	defer s.decisionMu.Unlock()
	if err := send(); err != nil {
		return err
	}
	d := s.decisions[runID]
	if d == nil {
		d = &trialDecision{}
		s.decisions[runID] = d
	}
	record(d)
	return nil
}

func (s *Server) signalEvent() {
	select {
	case s.events <- struct{}{}:
	default:
	}
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	h := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		h = parsedHost
	}
	h = strings.Trim(h, "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !isLoopbackHost(r.Host) {
		writeJSONError(w, http.StatusForbidden, "bridge accepts loopback Host headers only")
		return false
	}
	if mode := s.getenv("JARVIS_AGENT_MODE"); mode != "" {
		writeJSONError(w, http.StatusForbidden, "qualification bridge refuses agent environment")
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
		return false
	}
	got := auth[len(prefix):]
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
		return false
	}
	return true
}

func (s *Server) resolveRunID(requested string) (string, ExpectedForm, error) {
	s.mu.Lock()
	pinned := s.runID
	expected := s.expected
	s.mu.Unlock()
	if pinned != "" {
		if requested != "" && requested != pinned {
			return "", expected, errors.New("requested run_id does not match active qualification trial")
		}
		return pinned, expected, nil
	}
	if requested != "" {
		return requested, expected, nil
	}
	list := s.host.ListRuns()
	if list.DesktopOwner != "" {
		return list.DesktopOwner, expected, nil
	}
	if len(list.Runs) > 0 {
		return list.Runs[0].RunID, expected, nil
	}
	return "", expected, errors.New("no active run")
}

func (s *Server) privacyPolicy(obs *computer.Observation, expected ExpectedForm) computer.PrivacyPolicy {
	targets := []computer.Selector{
		{Role: "text_field", Name: "Member ID"},
		{Role: "text_field", Name: "Subaccount name"},
		{Role: "text_field", Name: "Passcode"},
	}
	targets = append(targets, s.sensitiveTargets...)
	watched := make([]string, 0, len(s.watched)+2)
	if expected.MemberID != "" {
		watched = append(watched, expected.MemberID)
	}
	if expected.SubaccountName != "" {
		watched = append(watched, expected.SubaccountName)
	}
	watched = append(watched, s.watched...)
	policy := computer.PrivacyPolicy{
		SensitiveTargets: targets,
		Watched:          watched,
	}
	if obs != nil {
		policy = capture.ScopeSurface(policy, obs.Surface)
	}
	return policy
}

func sanitizeObservationForBridge(obs *computer.Observation, policy computer.PrivacyPolicy) *computer.Observation {
	if obs == nil {
		return nil
	}
	// If a screenshot is present, run computer.Sanitize to mask sensitive pixel
	// rectangles and scrub watched values. Never fall back to serving unmasked pixels.
	if obs.Screenshot != nil && obs.Screenshot.Base64 != "" {
		safe, err := computer.Sanitize(*obs, policy)
		if err == nil {
			redactSensitiveNodes(&safe, policy)
			return &safe
		}
		stripped := capture.WithoutPixels(*obs)
		stripped.Nodes = append([]computer.Node(nil), obs.Nodes...)
		redactSensitiveNodes(&stripped, policy)
		return &stripped
	}
	cloned := *obs
	cloned.Nodes = append([]computer.Node(nil), obs.Nodes...)
	redactSensitiveNodes(&cloned, policy)
	return &cloned
}

func redactSensitiveNodes(obs *computer.Observation, policy computer.PrivacyPolicy) {
	obs.Surface.Title = policy.Scrub(obs.Surface.Title)
	obs.Surface.URL = policy.Scrub(obs.Surface.URL)
	for i := range obs.Nodes {
		n := &obs.Nodes[i]
		n.Name = policy.Scrub(n.Name)
		n.Handle.Key = policy.Scrub(n.Handle.Key)
		if n.Secure {
			n.Value = nil
		}
		if n.Value == nil {
			continue
		}
		sensitive := false
		for _, sel := range policy.SensitiveTargets {
			if (sel.Role == "" || sel.Role == n.Role) && (sel.Name == "" || sel.Name == n.Name) {
				sensitive = true
				break
			}
		}
		if sensitive {
			redacted := "[redacted]"
			n.Value = &redacted
		} else {
			scrubbed := policy.Scrub(*n.Value)
			n.Value = &scrubbed
		}
	}
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !isLoopbackHost(r.Host) {
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; img-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_, _ = io.WriteString(w, workbenchBridgeHTML)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	runID, expected, err := s.resolveRunID(r.URL.Query().Get("run_id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	view, err := s.host.Get(runID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if view.Operator != "" {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("run is %s-operated and cannot use qualification bridge", view.Operator))
		return
	}
	policy := s.privacyPolicy(view.Observation, expected)
	safeObs := sanitizeObservationForBridge(view.Observation, policy)
	safeView := view
	safeView.Observation = safeObs

	controls := make([]ControlInfo, 0)
	if safeObs != nil {
		for _, n := range safeObs.Nodes {
			if !n.Enabled {
				continue
			}
			var valCopy *string
			if n.Value != nil {
				v := *n.Value
				valCopy = &v
			}
			var boundsCopy *computer.Bounds
			if n.Bounds != nil {
				b := *n.Bounds
				boundsCopy = &b
			}
			controls = append(controls, ControlInfo{
				ID:       n.ID,
				Role:     n.Role,
				Name:     n.Name,
				Value:    valCopy,
				Editable: n.Editable,
				Bounds:   boundsCopy,
			})
		}
	}

	snap := SessionSnapshot{
		RunID:           view.RunID,
		SessionID:       view.State.SessionID,
		Epoch:           view.State.Epoch,
		Phase:           view.State.Phase,
		Controller:      view.Controller,
		Finished:        view.Finished,
		Reason:          view.State.Reason,
		PendingActionID: view.PendingActionID,
		Expected:        expected,
		Interventions:   view.Interventions,
		Controls:        controls,
		Observation:     safeObs,
	}
	if view.State.Phase == workflow.AwaitingApproval && !view.Finished {
		prompt, promptErr := MakeApprovalPrompt(safeView, runID, expected)
		if promptErr != nil {
			snap.ApprovalError = promptErr.Error()
		} else {
			snap.Approval = &prompt
		}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read control body")
		return
	}
	var req ControlRequest
	if err := workflow.DecodeStrict(raw, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	runID, expected, err := s.resolveRunID(req.RunID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	view, err := s.host.Get(runID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if view.Operator != "" {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("run is %s-operated and cannot use qualification bridge", view.Operator))
		return
	}
	if view.Finished {
		writeJSONError(w, http.StatusConflict, "run is already finished")
		return
	}

	// Every control names the run and epoch it was decided on. A request that
	// left them out would act on whatever is current when it arrives.
	if req.RunID == "" || req.Epoch != view.State.Epoch {
		writeJSONError(w, http.StatusConflict, "control must name the current run_id and epoch")
		return
	}
	if req.ObservationID != "" && (view.Observation == nil || req.ObservationID != view.Observation.ID) {
		writeJSONError(w, http.StatusConflict, "stale observation")
		return
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	switch kind {
	case "approve":
		policy := s.privacyPolicy(view.Observation, expected)
		safeView := view
		safeView.Observation = sanitizeObservationForBridge(view.Observation, policy)
		prompt, err := MakeApprovalPrompt(safeView, runID, expected)
		if err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		if req.Epoch != prompt.Form.Epoch || req.ActionID != prompt.Form.ActionID || req.ObservationID != prompt.Form.ObservationID || subtle.ConstantTimeCompare([]byte(req.Digest), []byte(prompt.Digest)) != 1 {
			writeJSONError(w, http.StatusConflict, "approval identity or digest mismatch")
			return
		}
		ctrl := computer.Control{
			Kind:          "approve",
			Epoch:         prompt.Form.Epoch,
			ActionID:      prompt.Form.ActionID,
			ObservationID: prompt.Form.ObservationID,
		}
		// Recorded together with the control: the run can finish before Control
		// returns, and the waiter reads the grants once it sees that.
		err = s.decide(runID, func() error { return s.host.Control(ctx, runID, ctrl) }, func(d *trialDecision) {
			if !slices.Contains(d.granted, prompt.Form.ActionID) {
				d.granted = append(d.granted, prompt.Form.ActionID)
			}
		})
		if err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "approve", "action_id": prompt.Form.ActionID})

	case "deny":
		if view.State.Phase != workflow.AwaitingApproval {
			writeJSONError(w, http.StatusConflict, "run is not awaiting approval")
			return
		}
		ctrl := computer.Control{
			Kind:          "deny",
			Epoch:         view.State.Epoch,
			ActionID:      view.PendingActionID,
			ObservationID: view.State.Observation.ID,
		}
		err = s.decide(runID, func() error { return s.host.Control(ctx, runID, ctrl) }, func(d *trialDecision) { d.denied = true })
		if err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "deny"})

	case "cancel":
		if err := s.host.Control(ctx, runID, computer.Control{Kind: "cancel", Epoch: view.State.Epoch}); err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "cancel"})

	case "takeover":
		if err := s.host.Takeover(ctx, runID); err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "takeover"})

	case "handback":
		if err := s.host.Handback(ctx, runID); err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "handback"})

	case "human_act":
		if view.State.Phase != workflow.Paused {
			writeJSONError(w, http.StatusConflict, "human_act requires a paused run")
			return
		}
		// No request may carry an act spec of its own: it would name a control
		// without the check that only one has that name.
		spec, specErr := buildSpecFromTarget(view.Observation, req.TargetID, req.ActionKind, req.Text)
		if specErr != nil {
			writeJSONError(w, http.StatusBadRequest, specErr.Error())
			return
		}
		if err := s.host.ActHuman(ctx, runID, spec); err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.signalEvent()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "kind": "human_act"})

	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported control kind %q", req.Kind))
	}
}

// quoteSpec double-quotes s for an act spec. strconv.Quote is wrong here: the
// spec parser drops the backslash of every escape, so "\n" would arrive as "n".
func quoteSpec(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func buildSpecFromTarget(obs *computer.Observation, targetID, actionKind, text string) (string, error) {
	if obs == nil {
		return "", errors.New("current observation is unavailable")
	}
	targetID = strings.TrimSpace(targetID)
	actionKind = strings.ToLower(strings.TrimSpace(actionKind))
	if targetID == "" || actionKind == "" {
		return "", errors.New("human_act requires target_id and action_kind")
	}
	var found *computer.Node
	for i := range obs.Nodes {
		if obs.Nodes[i].ID == targetID && obs.Nodes[i].Enabled {
			found = &obs.Nodes[i]
			break
		}
	}
	if found == nil {
		return "", fmt.Errorf("no enabled control with target_id %q", targetID)
	}
	// ActHuman resolves a control by name and takes the first match, so a name
	// two enabled controls share could act on the one the operator did not pick.
	named := 0
	for i := range obs.Nodes {
		if obs.Nodes[i].Name == found.Name && obs.Nodes[i].Enabled {
			named++
		}
	}
	if named != 1 {
		return "", fmt.Errorf("%d enabled controls are named %q; act on the native window instead", named, found.Name)
	}
	quotedName := quoteSpec(found.Name)
	switch actionKind {
	case "press", "click":
		return actionKind + " " + quotedName, nil
	case "set_value", "type_text":
		if strings.TrimSpace(text) == "" {
			return "", errors.New("set_value/type_text requires non-empty text")
		}
		return actionKind + " " + quotedName + " " + quoteSpec(text), nil
	default:
		return "", fmt.Errorf("unsupported action_kind %q", actionKind)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

const workbenchBridgeHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Jarvis Qualification Workbench Bridge</title>
<style>
  :root { --bg:#0f172a; --panel:#1e293b; --border:#334155; --text:#e2e8f0; --muted:#94a3b8; --accent:#38bdf8; --ok:#22c55e; --warn:#f59e0b; --danger:#ef4444; }
  * { box-sizing:border-box; }
  body { margin:0; font-family:system-ui,-apple-system,sans-serif; background:var(--bg); color:var(--text); }
  header { padding:14px 20px; border-bottom:1px solid var(--border); display:flex; justify-content:space-between; align-items:center; gap:12px; flex-wrap:wrap; }
  header h1 { margin:0; font-size:17px; font-weight:600; }
  .badge { padding:3px 10px; border-radius:999px; font-size:12px; font-weight:600; background:#1e3a5f; color:var(--accent); }
  .token-bar { display:flex; gap:8px; align-items:center; }
  input, button { font:inherit; border-radius:6px; border:1px solid var(--border); padding:7px 11px; background:#0b1220; color:var(--text); }
  button { cursor:pointer; font-weight:600; }
  button.primary { background:#0284c7; border-color:#0284c7; color:#fff; }
  button.ok { background:#16a34a; border-color:#16a34a; color:#fff; }
  button.warn { background:#d97706; border-color:#d97706; color:#fff; }
  button.danger { background:#dc2626; border-color:#dc2626; color:#fff; }
  main { display:grid; grid-template-columns:1.35fr 1fr; gap:16px; padding:16px 20px; max-width:1400px; margin:0 auto; }
  .card { background:var(--panel); border:1px solid var(--border); border-radius:10px; padding:14px; }
  .card h2 { margin:0 0 10px; font-size:14px; text-transform:uppercase; letter-spacing:.04em; color:var(--muted); }
  .stage { position:relative; background:#020617; border:1px solid var(--border); border-radius:8px; overflow:hidden; min-height:260px; display:flex; align-items:center; justify-content:center; }
  .stage-wrap { position:relative; display:inline-block; max-width:100%; }
  .stage img { display:block; max-width:100%; height:auto; }
  .visual-box { position:absolute; border:2px solid #22c55e; background:rgba(34,197,94,0.18); pointer-events:none; }
  .visual-dot { position:absolute; width:10px; height:10px; margin:-5px 0 0 -5px; border-radius:50%; background:#f59e0b; border:2px solid #fff; pointer-events:none; }
  .meta { display:grid; grid-template-columns:repeat(2,minmax(0,1fr)); gap:8px; font-size:13px; margin-bottom:12px; }
  .meta div { background:#0f172a; padding:8px 10px; border-radius:6px; border:1px solid var(--border); overflow-wrap:anywhere; }
  .meta strong { display:block; font-size:11px; color:var(--muted); text-transform:uppercase; margin-bottom:2px; }
  .actions { display:flex; gap:8px; flex-wrap:wrap; margin:10px 0; }
  .ctrl-list { display:flex; flex-direction:column; gap:8px; max-height:360px; overflow:auto; }
  .ctrl-item { background:#0f172a; border:1px solid var(--border); border-radius:8px; padding:9px 10px; display:flex; flex-direction:column; gap:6px; }
  .ctrl-head { display:flex; justify-content:space-between; gap:8px; font-size:13px; }
  .ctrl-row { display:flex; gap:6px; align-items:center; }
  .ctrl-row input { flex:1; }
  .digest { font-family:ui-monospace,SFMono-Regular,monospace; font-size:11px; word-break:break-all; color:var(--accent); background:#0f172a; padding:8px; border-radius:6px; border:1px solid var(--border); }
  #status-msg { font-size:13px; color:var(--muted); margin-top:8px; }
</style>
</head>
<body>
<header>
  <h1>Jarvis Qualification Operator Bridge <span id="phase-badge" class="badge">disconnected</span></h1>
  <div class="token-bar">
    <input id="token-input" type="password" placeholder="Session token" size="32">
    <button class="primary" onclick="connect()">Connect</button>
  </div>
</header>
<main>
  <section class="card">
    <h2>Masked Observation &amp; Visual Target</h2>
    <div id="stage" class="stage"><span style="color:#94a3b8">Connect with the session token printed when the bridge started.</span></div>
    <div id="approval-panel" style="display:none;margin-top:12px;">
      <h2>Approval Checkpoint</h2>
      <div id="visual-meta" class="meta"></div>
      <div id="approval-digest" class="digest"></div>
      <div class="actions">
        <button class="ok" onclick="submitApproval()">Approve Bound Action</button>
        <button class="warn" onclick="sendControl({kind:'deny'})">Deny</button>
        <button class="danger" onclick="sendControl({kind:'cancel'})">Cancel</button>
      </div>
    </div>
  </section>
  <section class="card">
    <h2>Session &amp; Takeover Controls</h2>
    <div id="session-meta" class="meta"></div>
    <div class="actions">
      <button class="primary" onclick="sendControl({kind:'takeover'})">Takeover</button>
      <button class="ok" onclick="sendControl({kind:'handback'})">Handback</button>
      <button class="danger" onclick="sendControl({kind:'cancel'})">Cancel Run</button>
    </div>
    <h2>Enabled Controls (Accessibility Tree)</h2>
    <div id="controls" class="ctrl-list"></div>
    <div id="status-msg"></div>
  </section>
</main>
<script>
let token = "";
let lastSession = null;
let timer = null;

(function initFromHash() {
  const m = (location.hash || "").match(/token=([0-9a-fA-F]+)/);
  if (m) {
    token = m[1];
    document.getElementById("token-input").value = token;
    history.replaceState(null, "", location.pathname);
    connect();
  }
})();

function connect() {
  token = document.getElementById("token-input").value.trim();
  if (!token) return;
  if (timer) clearInterval(timer);
  poll();
  timer = setInterval(poll, 750);
}

async function poll() {
  if (!token) return;
  try {
    const res = await fetch("/api/session", { headers: { "Authorization": "Bearer " + token } });
    const data = await res.json();
    if (!res.ok) {
      setStatus("Error: " + (data.error || res.status));
      return;
    }
    lastSession = data;
    render(data);
  } catch (e) {
    setStatus("Bridge unreachable: " + e.message);
  }
}

function setStatus(msg) {
  document.getElementById("status-msg").textContent = msg;
}

function render(s) {
  document.getElementById("phase-badge").textContent = s.phase || "unknown";
  const meta = document.getElementById("session-meta");
  meta.innerHTML = "";
  const pairs = [
    ["Run ID", s.run_id],
    ["Session / Epoch", (s.session_id || "-") + " / " + s.epoch],
    ["Controller", s.controller || "automation"],
    ["Expected", [s.expected?.Tenant, s.expected?.MemberID, s.expected?.SubaccountName].filter(Boolean).join(" · ") || "-"],
  ];
  for (const [k, v] of pairs) {
    const d = document.createElement("div");
    d.innerHTML = "<strong>" + esc(k) + "</strong>" + esc(String(v));
    meta.appendChild(d);
  }

  const stage = document.getElementById("stage");
  const shot = s.observation && s.observation.screenshot && s.observation.screenshot.base64;
  if (shot) {
    const wrap = document.createElement("div");
    wrap.className = "stage-wrap";
    const img = document.createElement("img");
    img.src = "data:" + (s.observation.screenshot.mime_type || "image/png") + ";base64," + shot;
    wrap.appendChild(img);
    const vis = s.approval && s.approval.form && s.approval.form.Visual;
    const fw = s.observation.screenshot.width || 1;
    const fh = s.observation.screenshot.height || 1;
    if (vis && vis.matched) {
      const box = document.createElement("div");
      box.className = "visual-box";
      box.style.left = (vis.matched.x / fw * 100) + "%";
      box.style.top = (vis.matched.y / fh * 100) + "%";
      box.style.width = (vis.matched.width / fw * 100) + "%";
      box.style.height = (vis.matched.height / fh * 100) + "%";
      wrap.appendChild(box);
      const dot = document.createElement("div");
      dot.className = "visual-dot";
      dot.style.left = ((vis.matched.x + (vis.click?.x || 0)) / fw * 100) + "%";
      dot.style.top = ((vis.matched.y + (vis.click?.y || 0)) / fh * 100) + "%";
      wrap.appendChild(dot);
    }
    stage.innerHTML = "";
    stage.appendChild(wrap);
  } else {
    stage.innerHTML = '<span style="color:#94a3b8">No masked screenshot available for current observation.</span>';
  }

  const ap = document.getElementById("approval-panel");
  if (s.approval) {
    ap.style.display = "block";
    document.getElementById("approval-digest").textContent = "Digest: " + s.approval.digest;
    const vm = document.getElementById("visual-meta");
    vm.innerHTML = "";
    const fields = [
      ["Action ID", s.approval.form.ActionID],
      ["Target ID", s.approval.form.TargetID],
    ];
    if (s.approval.form.Visual) {
      const m = s.approval.form.Visual.matched;
      fields.push(["Visual Anchor SHA", s.approval.form.Visual.anchor_sha256.slice(0, 16) + "..."]);
      fields.push(["Matched Box", m.x + "," + m.y + " " + m.width + "x" + m.height]);
    }
    for (const [k, v] of fields) {
      const d = document.createElement("div");
      d.innerHTML = "<strong>" + esc(k) + "</strong>" + esc(String(v));
      vm.appendChild(d);
    }
  } else {
    ap.style.display = "none";
  }

  const list = document.getElementById("controls");
  list.innerHTML = "";
  for (const c of (s.controls || [])) {
    const item = document.createElement("div");
    item.className = "ctrl-item";
    const head = document.createElement("div");
    head.className = "ctrl-head";
    head.innerHTML = "<span><strong>" + esc(c.name || c.id) + "</strong> (" + esc(c.role) + ")</span><span style='color:#94a3b8'>" + esc(c.id) + "</span>";
    item.appendChild(head);
    const row = document.createElement("div");
    row.className = "ctrl-row";
    if (c.editable) {
      const inp = document.createElement("input");
      inp.placeholder = "Enter value for " + c.name;
      const btn = document.createElement("button");
      btn.textContent = "Set Value";
      btn.onclick = () => sendControl({ kind: "human_act", target_id: c.id, action_kind: "set_value", text: inp.value });
      row.appendChild(inp);
      row.appendChild(btn);
    } else {
      const btn = document.createElement("button");
      btn.textContent = "Press";
      btn.onclick = () => sendControl({ kind: "human_act", target_id: c.id, action_kind: "press" });
      row.appendChild(btn);
    }
    item.appendChild(row);
    list.appendChild(item);
  }
}

async function submitApproval() {
  if (!lastSession || !lastSession.approval) return;
  const f = lastSession.approval.form;
  await sendControl({
    kind: "approve",
    run_id: f.RunID,
    epoch: f.Epoch,
    action_id: f.ActionID,
    observation_id: f.ObservationID,
    digest: lastSession.approval.digest,
  });
}

async function sendControl(payload) {
  if (!lastSession) return;
  const body = Object.assign({ run_id: lastSession.run_id, epoch: lastSession.epoch }, payload);
  if (body.target_id && lastSession.observation) body.observation_id = lastSession.observation.observation_id;
  const res = await fetch("/api/control", {
    method: "POST",
    headers: { "Authorization": "Bearer " + token, "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  const data = await res.json();
  if (!res.ok) {
    setStatus("Control rejected: " + (data.error || res.status));
  } else {
    setStatus("Sent " + body.kind);
    poll();
  }
}

function esc(s) {
  return s.replace(/[&<>"']/g, ch => ({ "&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;" }[ch]));
}
</script>
</body>
</html>
`
