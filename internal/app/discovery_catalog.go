package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	catalogSearchSchema    = `{"type":"object","properties":{"query":{"type":"string"}},"additionalProperties":false}`
	capabilityInvokeSchema = `{"type":"object","properties":{"id":{"type":"string"},"revision":{"type":"string"}},"required":["id"],"additionalProperties":false}`
)

type catalogSearchArgs struct {
	Query string `json:"query,omitempty"`
}

type capabilityInvokeArgs struct {
	ID       string `json:"id"`
	Revision string `json:"revision,omitempty"`
}

// catalogHint is a sanitized summary of an approved, human-promoted catalog
// capability used to seed discovery prompts and answer catalog_search calls.
type catalogHint struct {
	ID          string                       `json:"id"`
	Revision    string                       `json:"revision"`
	SHA256      string                       `json:"sha256"`
	Application string                       `json:"application"`
	Description string                       `json:"description"`
	Parameters  []workflow.Parameter         `json:"parameters"`
	Outputs     []workflow.OutputDecl        `json:"outputs,omitempty"`
	Outcomes    []workflow.OutcomeDef        `json:"outcomes,omitempty"`
	Targets     map[string]workflow.Selector `json:"targets,omitempty"`
	StepCount   int                          `json:"step_count"`
}

type catalogRouteMatch struct {
	Entry   catalog.Entry
	Program *workflow.Program
	Hint    catalogHint
}

type catalogRouteResult struct {
	// Exact is set only when a single unambiguous approved, human-promoted
	// capability strictly matches the tenant application, input parameters,
	// and task intent.
	Exact *catalogRouteMatch
	// Hints contains all approved, human-promoted capabilities for the active
	// tenant application whose parameters are satisfied by the supplied inputs.
	Hints []catalogRouteMatch
}

// approvedCatalogMatches returns every catalog entry that is StatusApproved,
// passes catalog.CheckUnattended and refuseAgentPromotion, matches application,
// and whose required parameters are satisfied by inputs (when checkInputs is true).
func (a *App) approvedCatalogMatches(application string, inputs map[string]workflow.Value, checkInputs bool) ([]catalogRouteMatch, error) {
	entries, err := a.Catalog().List()
	if err != nil {
		return nil, err
	}
	matches := make([]catalogRouteMatch, 0)
	for _, entry := range entries {
		if entry.Status != catalog.StatusApproved {
			continue
		}
		if err := catalog.CheckUnattended(entry); err != nil {
			continue
		}
		if err := a.refuseAgentPromotion(entry); err != nil {
			continue
		}
		prog, err := a.Compile(entry.Path)
		if err != nil {
			continue
		}
		if entry.SHA256 != "" && prog.Digest() != entry.SHA256 {
			continue
		}
		cap := prog.Capability()
		if application != "" && cap.Application != application {
			continue
		}
		if checkInputs && !catalogParametersCompatible(cap.Parameters, inputs) {
			continue
		}
		matches = append(matches, catalogRouteMatch{
			Entry:   entry,
			Program: prog,
			Hint:    catalogHintFromCapability(entry, cap),
		})
	}
	slices.SortFunc(matches, func(a, b catalogRouteMatch) int {
		if c := cmp.Compare(a.Entry.ID, b.Entry.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Entry.Revision, b.Entry.Revision)
	})
	return matches, nil
}

// routeDiscoveryCatalog deterministically inspects the catalog before
// agent.NewLoop starts. It filters strictly to approved, human-promoted entries
// matching the tenant application and input parameters. It only sets Exact when
// there is a single unambiguous strict match; ambiguous matches fall back to
// Hints for the decision model.
func (a *App) routeDiscoveryCatalog(application, task string, inputs map[string]workflow.Value) (catalogRouteResult, error) {
	matches, err := a.approvedCatalogMatches(application, inputs, true)
	if err != nil {
		return catalogRouteResult{}, err
	}
	res := catalogRouteResult{Hints: matches}
	if len(matches) == 0 {
		return res, nil
	}

	var exactCandidates []catalogRouteMatch
	for _, m := range matches {
		cap := m.Program.Capability()
		if !catalogParametersMatchStrict(cap.Parameters, inputs) {
			continue
		}
		if catalogTaskMatchesStrict(task, cap) {
			exactCandidates = append(exactCandidates, m)
		}
	}
	// Never auto-execute an ambiguous match.
	if len(exactCandidates) == 1 {
		exact := exactCandidates[0]
		res.Exact = &exact
	}
	return res, nil
}

// findApprovedCapability locates a specific approved, human-promoted capability
// by ID (and optional revision), enforcing catalog.CheckUnattended and
// refuseAgentPromotion before returning.
func (a *App) findApprovedCapability(application, id, revision string) (catalogRouteMatch, error) {
	id = strings.TrimSpace(id)
	revision = strings.TrimSpace(revision)
	if id == "" {
		return catalogRouteMatch{}, errors.New("capability id is required")
	}
	entries, err := a.Catalog().List()
	if err != nil {
		return catalogRouteMatch{}, err
	}
	var candidates []catalog.Entry
	for _, entry := range entries {
		if entry.ID != id {
			continue
		}
		if revision != "" && entry.Revision != revision {
			continue
		}
		candidates = append(candidates, entry)
	}
	if len(candidates) == 0 {
		return catalogRouteMatch{}, fmt.Errorf("capability %q not found in catalog", id)
	}
	// Check from latest revision backward when revision is omitted.
	slices.SortFunc(candidates, func(a, b catalog.Entry) int {
		return cmp.Compare(b.Revision, a.Revision)
	})
	var lastErr error
	for _, entry := range candidates {
		if err := catalog.CheckUnattended(entry); err != nil {
			lastErr = err
			continue
		}
		if err := a.refuseAgentPromotion(entry); err != nil {
			lastErr = err
			continue
		}
		prog, err := a.Compile(entry.Path)
		if err != nil {
			lastErr = err
			continue
		}
		if entry.SHA256 != "" && prog.Digest() != entry.SHA256 {
			lastErr = errors.New("catalog digest mismatch")
			continue
		}
		cap := prog.Capability()
		if application != "" && cap.Application != application {
			lastErr = fmt.Errorf("capability %q targets application %q, not %q", id, cap.Application, application)
			continue
		}
		return catalogRouteMatch{
			Entry:   entry,
			Program: prog,
			Hint:    catalogHintFromCapability(entry, cap),
		}, nil
	}
	if lastErr != nil {
		return catalogRouteMatch{}, lastErr
	}
	return catalogRouteMatch{}, fmt.Errorf("no approved human-promoted revision found for capability %q", id)
}

func catalogParametersCompatible(params []workflow.Parameter, inputs map[string]workflow.Value) bool {
	for _, p := range params {
		v, ok := inputs[p.Name]
		if !ok {
			return false
		}
		if p.Type != "" && v.Type != "" && v.Type != p.Type {
			return false
		}
	}
	return true
}

func catalogParametersMatchStrict(params []workflow.Parameter, inputs map[string]workflow.Value) bool {
	if len(params) != len(inputs) {
		return false
	}
	return catalogParametersCompatible(params, inputs)
}

func catalogTaskMatchesStrict(task string, cap workflow.Capability) bool {
	normTask := normalizeIntentText(task)
	if normTask == "" {
		return false
	}
	normID := strings.ToLower(strings.TrimSpace(cap.ID))
	if normID != "" && containsExactIdentifier(strings.ToLower(task), normID) {
		return true
	}
	normDesc := normalizeIntentText(cap.Description)
	if normDesc != "" && normTask == normDesc {
		return true
	}
	return false
}

func containsExactIdentifier(text, id string) bool {
	idx := strings.Index(text, id)
	for idx >= 0 {
		beforeOK := idx == 0 || !isIdentChar(text[idx-1])
		end := idx + len(id)
		afterOK := end == len(text) || !isIdentChar(text[end])
		if beforeOK && afterOK {
			return true
		}
		next := strings.Index(text[end:], id)
		if next < 0 {
			break
		}
		idx = end + next
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '.' || b == '-'
}

func normalizeIntentText(s string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
	return strings.Join(fields, " ")
}

func catalogHintFromCapability(entry catalog.Entry, cap workflow.Capability) catalogHint {
	targets := make(map[string]workflow.Selector, len(cap.Targets))
	for k, v := range cap.Targets {
		targets[k] = v.Clone()
	}
	return catalogHint{
		ID:          entry.ID,
		Revision:    entry.Revision,
		SHA256:      entry.SHA256,
		Application: cap.Application,
		Description: cap.Description,
		Parameters:  append([]workflow.Parameter(nil), cap.Parameters...),
		Outputs:     append([]workflow.OutputDecl(nil), cap.Outputs...),
		Outcomes:    append([]workflow.OutcomeDef(nil), cap.Outcomes...),
		Targets:     targets,
		StepCount:   len(cap.Steps),
	}
}

func filterCatalogHints(matches []catalogRouteMatch, query string) []catalogHint {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]catalogHint, 0, len(matches))
	for _, m := range matches {
		if q == "" ||
			strings.Contains(strings.ToLower(m.Hint.ID), q) ||
			strings.Contains(strings.ToLower(m.Hint.Description), q) {
			out = append(out, m.Hint)
		}
	}
	return out
}

func formatCatalogHintsForPrompt(matches []catalogRouteMatch) string {
	if len(matches) == 0 {
		return ""
	}
	hints := make([]catalogHint, 0, len(matches))
	for _, m := range matches {
		hints = append(hints, m.Hint)
	}
	raw, err := json.Marshal(hints)
	if err != nil {
		return ""
	}
	return "\nApproved catalog capabilities and stable selector hints for this application (use capability_invoke or reuse these selectors): " + string(raw)
}
