package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// The catalog says only "approved". Were it moved first, a promotion history
// that could not be written would leave an agent's approval looking like a
// person's.
func TestPromotionIsRefusedWhenItsRecordCannotBeWritten(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/create-subaccount.json", false, nil)
	// A file where the directory belongs: this fails for root too.
	if err := os.WriteFile(filepath.Join(root, ".local", "promotions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := withOperator(context.Background(), OperatorAgent)
	if _, err := a.recordPromotion(ctx, entry, a.requestOperator(ctx), "", ""); err == nil {
		t.Fatal("a promotion nobody recorded succeeded")
	}
	got, err := a.Catalog().Get(entry.ID, entry.Revision)
	if err != nil || got.Promoted {
		t.Fatalf("the catalog was promoted without a record: %+v, %v", got, err)
	}
}

func TestUnattendedRefusesAnApprovalWithNoRecord(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	if err := a.Catalog().Approve(entry.ID, entry.Revision, entry.SHA256); err != nil {
		t.Fatal(err)
	}
	if err := a.RequireApprovedForUnattended(entry.Path); err == nil || !strings.Contains(err.Error(), "no promotion record") {
		t.Fatalf("an approval nobody recorded was admitted: %v", err)
	}
}

// The workbench and an agent's daemon are separate processes on one root.
func TestConcurrentPromotionsKeepEveryRecord(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	other, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	const each = 20
	var wg sync.WaitGroup
	for _, host := range []*App{a, other} {
		wg.Go(func() {
			for range each {
				if _, err := host.PromoteCatalogInteractive(entry.ID, entry.Revision); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	history, err := a.CatalogHistory(entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	agent := 0
	for _, h := range history {
		if h.PromotedBy == OperatorAgent {
			agent++
		}
	}
	if len(history) != 2*each || agent != each {
		t.Fatalf("%d records, %d of the agent's; want %d and %d", len(history), agent, 2*each, each)
	}
}

func TestAgentTaskCannotUseAnApprovalToken(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/create-subaccount.json", false, nil)
	req := TaskRunRequest{
		Tenant: "north", Task: "create a subaccount", CapabilityID: entry.ID,
		ApprovalTokenPath: filepath.Join(root, "token.json"), operator: OperatorAgent,
	}
	if _, err := a.RunTask(context.Background(), req); err == nil || !strings.Contains(err.Error(), "approval token") {
		t.Fatalf("RunTask = %v", err)
	}
	if history, err := a.CatalogHistory(entry.ID); err != nil || len(history) != 0 {
		t.Fatalf("history %+v, %v", history, err)
	}
}

// balanceRevision registers another revision of bank.balance.
func balanceRevision(t *testing.T, a *App, root, revision string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c workflow.Capability
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Revision = revision
	if raw, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Catalog().Put(p); err != nil {
		t.Fatal(err)
	}
}

// Any agent may register a draft, so a draft must never run in place of the
// revision a person reviewed, whatever number or sentence it carries.
func TestARegisteredDraftDoesNotOutrankTheApprovedRevision(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, nil)
	balanceRevision(t, a, root, "99")
	for name, req := range map[string]TaskRunRequest{
		"named":      {CapabilityID: entry.ID, Task: "anything"},
		"described":  {Task: entry.Description},
		"paraphrase": {Task: "look up the balance of a member"},
		"unattended": {Task: entry.Description, Unattended: true},
	} {
		req.Tenant, req.Inputs = "north", balanceInputs()
		m, err := a.MatchTask(req, nil)
		if err != nil || m == nil || m.CapabilityID != entry.ID || m.Revision != entry.Revision || !m.Approved {
			t.Errorf("%s: matched %+v, %v", name, m, err)
		}
	}
	// Once the approved revision has drifted, another one may take its place,
	// but only where a person can stop it.
	if err := a.taskMemory.SetDrifted(TaskMemoryEntry{
		Tenant: "north", Application: BankApplication, CapabilityID: entry.ID, Revision: entry.Revision,
		CapabilitySHA256: entry.SHA256, CapabilityPath: entry.Path, ReadOnly: true,
		TaskDescriptions: []string{entry.Description}, UpdatedAt: time.Now().Format(time.RFC3339),
	}, true); err != nil {
		t.Fatal(err)
	}
	for unattended, want := range map[bool]string{false: "99", true: entry.Revision} {
		m, err := a.MatchTask(TaskRunRequest{Tenant: "north", Task: "x", CapabilityID: entry.ID, Inputs: balanceInputs(), Unattended: unattended}, nil)
		if err != nil || m == nil || m.Revision != want {
			t.Errorf("drifted, unattended=%v: matched %+v, %v", unattended, m, err)
		}
	}
}
