package app

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/axdiff"
	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	defaultAXQueryLimit = 100
	maxAXQueryLimit     = 500
)

// AXObserveRequest requests an ephemeral read-only background accessibility
// snapshot for a reviewed desktop tenant profile without opening an interactive
// session or acquiring a desktop lock.
type AXObserveRequest struct {
	Tenant string `json:"tenant"`
	PID    uint32 `json:"pid,omitempty"`
	Window string `json:"window,omitempty"`
}

// AXObserveResult is the normalized, scrubbed accessibility tree snapshot
// returned by jarvis.ax.observe.
type AXObserveResult struct {
	Tenant        string           `json:"tenant"`
	Application   string           `json:"application"`
	PID           uint32           `json:"pid"`
	Surface       computer.Surface `json:"surface"`
	ObservationID string           `json:"observation_id,omitempty"`
	Complete      bool             `json:"complete"`
	NodeCount     int              `json:"node_count"`
	Snapshot      string           `json:"snapshot"`
}

// AXQueryRequest filters visible OS accessibility controls for a reviewed
// desktop tenant profile without opening a desktop-locking session.
type AXQueryRequest struct {
	Tenant     string `json:"tenant"`
	PID        uint32 `json:"pid,omitempty"`
	Window     string `json:"window,omitempty"`
	Role       string `json:"role,omitempty"`
	Name       string `json:"name,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	Query      string `json:"query,omitempty"`
	Editable   *bool  `json:"editable,omitempty"`
	Enabled    *bool  `json:"enabled,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// AXNode is one normalized, scrubbed accessibility element returned by
// jarvis.ax.query.
type AXNode struct {
	ID          string           `json:"id"`
	Role        string           `json:"role"`
	Name        string           `json:"name,omitempty"`
	Value       string           `json:"value,omitempty"`
	Identifier  string           `json:"identifier,omitempty"`
	Parent      string           `json:"parent,omitempty"`
	Bounds      *computer.Bounds `json:"bounds,omitempty"`
	ToggleState string           `json:"toggle_state,omitempty"`
	Focused     bool             `json:"focused,omitempty"`
	Secure      bool             `json:"secure,omitempty"`
	Enabled     bool             `json:"enabled"`
	Editable    bool             `json:"editable,omitempty"`
	Actions     []string         `json:"actions,omitempty"`
}

// AXQueryResult holds filtered normalized accessibility elements and their
// compact axdiff encoding.
type AXQueryResult struct {
	Tenant        string           `json:"tenant"`
	Application   string           `json:"application"`
	PID           uint32           `json:"pid"`
	Surface       computer.Surface `json:"surface"`
	ObservationID string           `json:"observation_id,omitempty"`
	Complete      bool             `json:"complete"`
	TotalNodes    int              `json:"total_nodes"`
	Matched       int              `json:"matched"`
	Nodes         []AXNode         `json:"nodes"`
	Snapshot      string           `json:"snapshot"`
}

func (a *App) configureAX(register opRegistrar) error {
	return errors.Join(
		register("jarvis.ax.observe", handler(func(ctx context.Context, p AXObserveRequest) (AXObserveResult, error) {
			return a.ObserveAX(ctx, p)
		})),
		register("jarvis.ax.query", handler(func(ctx context.Context, p AXQueryRequest) (AXQueryResult, error) {
			return a.QueryAX(ctx, p)
		})),
	)
}

// ObserveAX attaches ephemerally in read-only background mode, captures a
// scrubbed compact accessibility snapshot, and detaches immediately without
// creating an interactive session or holding a desktop lock.
func (a *App) ObserveAX(ctx context.Context, req AXObserveRequest) (AXObserveResult, error) {
	binding, pid, obs, err := a.observeAX(ctx, req.Tenant, req.PID, req.Window)
	if err != nil {
		return AXObserveResult{}, err
	}
	return AXObserveResult{
		Tenant:        binding.Profile.Tenant,
		Application:   binding.Profile.Application,
		PID:           pid,
		Surface:       obs.Surface,
		ObservationID: obs.ID,
		Complete:      obs.Complete,
		NodeCount:     len(obs.Nodes),
		Snapshot:      axdiff.EncodeCompact(obs),
	}, nil
}

// QueryAX attaches ephemerally in read-only background mode, returns filtered
// scrubbed accessibility nodes and a compact axdiff snapshot, and detaches
// immediately without holding a desktop lock.
func (a *App) QueryAX(ctx context.Context, req AXQueryRequest) (AXQueryResult, error) {
	if req.Limit < 0 {
		return AXQueryResult{}, errors.New("limit must be non-negative")
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultAXQueryLimit
	}
	if limit > maxAXQueryLimit {
		limit = maxAXQueryLimit
	}
	binding, pid, obs, err := a.observeAX(ctx, req.Tenant, req.PID, req.Window)
	if err != nil {
		return AXQueryResult{}, err
	}
	roleFilter := strings.TrimSpace(req.Role)
	nameFilter := req.Name
	identFilter := strings.TrimSpace(req.Identifier)
	queryFilter := strings.ToLower(strings.TrimSpace(req.Query))

	matchedComputerNodes := make([]computer.Node, 0)
	matchedAXNodes := make([]AXNode, 0)
	totalMatched := 0
	for _, n := range obs.Nodes {
		if roleFilter != "" && !strings.EqualFold(n.Role, roleFilter) {
			continue
		}
		if nameFilter != "" && n.Name != nameFilter {
			continue
		}
		if identFilter != "" && (n.Identifier == nil || *n.Identifier != identFilter) {
			continue
		}
		if req.Editable != nil && n.Editable != *req.Editable {
			continue
		}
		if req.Enabled != nil && n.Enabled != *req.Enabled {
			continue
		}
		if queryFilter != "" && !axNodeMatchesQuery(n, queryFilter) {
			continue
		}
		totalMatched++
		if len(matchedAXNodes) < limit {
			matchedComputerNodes = append(matchedComputerNodes, n)
			matchedAXNodes = append(matchedAXNodes, toAXNode(n))
		}
	}
	filteredObs := obs
	filteredObs.Nodes = matchedComputerNodes
	return AXQueryResult{
		Tenant:        binding.Profile.Tenant,
		Application:   binding.Profile.Application,
		PID:           pid,
		Surface:       obs.Surface,
		ObservationID: obs.ID,
		Complete:      obs.Complete,
		TotalNodes:    len(obs.Nodes),
		Matched:       totalMatched,
		Nodes:         matchedAXNodes,
		Snapshot:      axdiff.EncodeCompact(filteredObs),
	}, nil
}

func (a *App) observeAX(ctx context.Context, tenant string, pid uint32, window string) (binding tenantBinding, resolvedPID uint32, obs computer.Observation, err error) {
	if err = ctx.Err(); err != nil {
		return tenantBinding{}, 0, computer.Observation{}, err
	}
	if strings.TrimSpace(tenant) == "" {
		return tenantBinding{}, 0, computer.Observation{}, errors.New("ax inspection requires a reviewed tenant profile")
	}
	if len(window) > 512 {
		return tenantBinding{}, 0, computer.Observation{}, errors.New("window title filter is too long")
	}
	binding, err = a.profile(tenant)
	if err != nil {
		return tenantBinding{}, 0, computer.Observation{}, err
	}
	if pid == 0 && binding.Profile.Application != BankApplication {
		return tenantBinding{}, 0, computer.Observation{}, errPIDRequired(binding.Profile.Application)
	}
	runID, err := identifier()
	if err != nil {
		return tenantBinding{}, 0, computer.Observation{}, err
	}
	// Read-only background attachment: never acquires App.active (the desktop
	// lock) and never creates an interactive session.
	as, err := a.openAppSession(ctx, appSessionOptions{
		RunID:           runID,
		Application:     binding.Profile.Application,
		Tenant:          binding.Profile.Tenant,
		PID:             pid,
		Mode:            computer.ModeBackground,
		BankDirName:     runID,
		ReadOnlyTargets: binding.Profile.ReadOnlyTargets,
		WindowMatcher:   binding.Profile.windowMatcher(),
		Sandbox:         binding.Policy.CompileSandboxManifest(),
		MismatchError: func(computer.Window) error {
			return errors.New("attached window does not match the reviewed tenant profile")
		},
	})
	if err != nil {
		return tenantBinding{}, 0, computer.Observation{}, err
	}
	defer as.close(&err, nil)

	rawObs, err := as.client.Observe(ctx, as.session)
	if err != nil {
		return tenantBinding{}, 0, computer.Observation{}, err
	}
	if window != "" && rawObs.Surface.Title != window {
		return tenantBinding{}, 0, computer.Observation{}, errors.New("target window does not match expected title")
	}
	resolvedPID = as.session.EffectiveSurface().PID
	if resolvedPID == 0 {
		resolvedPID = pid
	}
	cleanObs := a.scrubAXObservation(capture.WithoutPixels(rawObs), binding.Policy)
	return binding, resolvedPID, cleanObs, nil
}

func (a *App) scrubAXObservation(obs computer.Observation, policy PolicyDocument) computer.Observation {
	scrubber := a.newScrubber()
	clean := func(s string) string {
		if s == "" {
			return ""
		}
		return scrubber.Clean(s)
	}
	out := ownedCopy(obs)
	out.Surface.Title = clean(out.Surface.Title)
	out.Surface.ProcessIdentity = clean(out.Surface.ProcessIdentity)
	out.Surface.Origin = clean(out.Surface.Origin)
	for i := range out.Nodes {
		n := &out.Nodes[i]
		sensitive := isSensitiveAXNode(*n, policy)
		n.Name = clean(n.Name)
		if n.Identifier != nil {
			v := clean(*n.Identifier)
			n.Identifier = &v
		}
		if n.Value != nil {
			if sensitive {
				if *n.Value != "" {
					redacted := "[redacted]"
					n.Value = &redacted
				}
			} else {
				v := clean(*n.Value)
				n.Value = &v
			}
		}
	}
	return out
}

func isSensitiveAXNode(n computer.Node, policy PolicyDocument) bool {
	if n.Secure || strings.EqualFold(strings.TrimSpace(n.Role), "password") {
		return true
	}
	for _, s := range policy.SensitiveTargets {
		if s.Role != "" && !strings.EqualFold(s.Role, n.Role) {
			continue
		}
		if s.Name != "" && s.Name != n.Name {
			continue
		}
		if s.Identifier != "" && (n.Identifier == nil || *n.Identifier != s.Identifier) {
			continue
		}
		if s.Role != "" || s.Name != "" || s.Identifier != "" {
			return true
		}
	}
	return false
}

func axNodeMatchesQuery(n computer.Node, lowerQuery string) bool {
	if strings.Contains(strings.ToLower(n.Name), lowerQuery) ||
		strings.Contains(strings.ToLower(n.Role), lowerQuery) {
		return true
	}
	if n.Value != nil && strings.Contains(strings.ToLower(*n.Value), lowerQuery) {
		return true
	}
	if n.Identifier != nil && strings.Contains(strings.ToLower(*n.Identifier), lowerQuery) {
		return true
	}
	return false
}

func toAXNode(n computer.Node) AXNode {
	out := AXNode{
		ID:       n.ID,
		Role:     n.Role,
		Name:     n.Name,
		Focused:  n.Focused,
		Secure:   n.Secure,
		Enabled:  n.Enabled,
		Editable: n.Editable,
	}
	if n.Value != nil {
		out.Value = *n.Value
	}
	if n.Identifier != nil {
		out.Identifier = *n.Identifier
	}
	if n.Parent != nil {
		out.Parent = *n.Parent
	}
	if n.Bounds != nil {
		b := *n.Bounds
		out.Bounds = &b
	}
	if n.ToggleState != nil {
		out.ToggleState = *n.ToggleState
	}
	if len(n.Actions) > 0 {
		out.Actions = slices.Clone(n.Actions)
		slices.Sort(out.Actions)
	}
	return out
}
