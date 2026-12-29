package app

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestParseActSpec(t *testing.T) {
	kind, name, text, err := parseActSpec("press Dismiss")
	if err != nil || kind != "press" || name != "Dismiss" || text != nil {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	kind, name, text, err = parseActSpec(`press "New subaccount"`)
	if err != nil || kind != "press" || name != "New subaccount" || text != nil {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	kind, name, text, err = parseActSpec("set_value Passcode BRANCH-7741")
	if err != nil || kind != "set_value" || name != "Passcode" || text == nil || *text != "BRANCH-7741" {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	kind, name, text, err = parseActSpec(`set_value "Member ID" M-1001`)
	if err != nil || kind != "set_value" || name != "Member ID" || text == nil || *text != "M-1001" {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	kind, name, text, err = parseActSpec(`type_text "Subaccount name" "Rainy day"`)
	if err != nil || kind != "type_text" || name != "Subaccount name" || text == nil || *text != "Rainy day" {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	kind, name, text, err = parseActSpec(`set_value 'Subaccount name' Qualification`)
	if err != nil || kind != "set_value" || name != "Subaccount name" || text == nil || *text != "Qualification" {
		t.Fatalf("%s %s %v %v", kind, name, text, err)
	}
	for _, bad := range []string{
		"press",
		"type Hello",
		`set_value "Member ID M-1001`,
		`set_value "" M-1001`,
		`set_value "Member ID"`,
		`set_value "Member ID"M-1001`,
		`set_value "Member ID" ""`,
		`press ""`,
		`press "New subaccount" extra`,
	} {
		if _, _, _, err = parseActSpec(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestStuckReasonCodesExported(t *testing.T) {
	if computer.ReasonLadderExhausted == "" || computer.InterventionRequested == "" {
		t.Fatal("intervention constants missing")
	}
}
