package evidence

import (
	"strings"
	"testing"
)

func TestVerifyJournalBytesAcceptsV1AndV2AndRejectsSecretsOrBadTimings(t *testing.T) {
	v1 := strings.Join([]string{
		`{"kind":"observation","stage":"observe","action_id":"run:1","actor":"automation","epoch":1}`,
		`{"kind":"event","action_id":"run:1","actor":"automation","epoch":1}`,
	}, "\n") + "\n"
	resV1, err := VerifyJournalBytes([]byte(v1))
	if err != nil {
		t.Fatalf("v1 journal rejected: %v", err)
	}
	if resV1.SchemaVersion != 1 || resV1.RecordCount != 2 || resV1.TimingCount != 0 {
		t.Fatalf("unexpected v1 verification: %+v", resV1)
	}

	v2 := strings.Join([]string{
		`{"schema_version":2,"kind":"observation","stage":"discovery_capture","action_id":"","actor":"discovery","epoch":1,"timing":{"observation":14,"transport":0,"inference":0,"dispatch":0,"app_response":0,"feedback":1,"line":15,"total":15,"action":"desktop_observe","mode":"dry-run"}}`,
		`{"schema_version":2,"kind":"dry_run_step","stage":"dry_run","step_kind":"press","action_id":"run:step_01","actor":"discovery","epoch":1,"timing":{"observation":14,"transport":2,"inference":50,"dispatch":0,"app_response":0,"feedback":1,"line":67,"total":70,"action":"step_01","mode":"dry-run","label":"Search [redacted]"}}`,
	}, "\n") + "\n"
	resV2, err := VerifyJournalBytes([]byte(v2))
	if err != nil {
		t.Fatalf("v2 journal rejected: %v", err)
	}
	if resV2.SchemaVersion != 2 || resV2.RecordCount != 2 || resV2.TimingCount != 2 {
		t.Fatalf("unexpected v2 verification: %+v", resV2)
	}

	// Reject negative timing.
	neg := `{"schema_version":2,"kind":"action_timing","action_id":"run:1","actor":"discovery","epoch":1,"timing":{"observation":-5,"transport":0,"inference":0,"dispatch":0,"app_response":0,"feedback":0,"line":0,"total":0}}` + "\n"
	if _, err := VerifyJournalBytes([]byte(neg)); err == nil {
		t.Fatal("accepted negative timing duration")
	}

	// Reject timing on v1 record.
	badVer := `{"schema_version":1,"kind":"action_timing","action_id":"run:1","actor":"discovery","epoch":1,"timing":{"observation":5,"transport":0,"inference":0,"dispatch":0,"app_response":0,"feedback":0,"line":5,"total":5}}` + "\n"
	if _, err := VerifyJournalBytes([]byte(badVer)); err == nil {
		t.Fatal("accepted timing payload on schema_version 1")
	}

	// Reject unredacted API key in timing label.
	secret := `{"schema_version":2,"kind":"guide_overlay","action_id":"run:1","actor":"discovery","epoch":1,"timing":{"observation":1,"transport":0,"inference":0,"dispatch":1,"app_response":0,"feedback":0,"line":2,"total":2,"label":"key AIzaSyAbCdEfGhIjKlMnOpQrStUvWxYz"}}` + "\n"
	if _, err := VerifyJournalBytes([]byte(secret)); err == nil {
		t.Fatal("accepted unredacted secret in timing label")
	}

	// Reject unknown schema version.
	unknown := `{"schema_version":99,"kind":"event","action_id":"run:1","actor":"automation","epoch":1}` + "\n"
	if _, err := VerifyJournalBytes([]byte(unknown)); err == nil {
		t.Fatal("accepted unsupported schema_version 99")
	}
}
