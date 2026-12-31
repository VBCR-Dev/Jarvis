package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestArtifactBindingDetectsContentAndSymlinkRetargeting(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	second := filepath.Join(dir, "second")
	if err := os.WriteFile(first, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	binding, err := bindFile(first)
	if err != nil {
		t.Fatal(err)
	}
	p := provenance{Files: map[string]fileBinding{"bank": binding}}
	if err = p.check(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(first, []byte("modified"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = p.check(); err == nil {
		t.Fatal("changed binary retained old identity")
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err = os.WriteFile(second, []byte("other"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err = os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	binding, err = bindFile(link)
	if err != nil {
		t.Fatal(err)
	}
	p.Files["bank"] = binding
	if err = os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	if err = p.check(); err == nil {
		t.Fatal("retargeted executable symlink retained old identity")
	}
}

func TestScenarioArtifactsAndProvenanceBindingForNewScenarios(t *testing.T) {
	cases := []struct {
		scenario   string
		capability string
		contract   string
	}{
		{"session-expired", "examples/create-subaccount.json", "scenarios/subaccount-session-expired.contract.json"},
		{"visual-click", "examples/visual-click.json", "scenarios/visual-click.contract.json"},
		{"uncertain-delivery", "examples/create-subaccount.json", "scenarios/subaccount.contract.json"},
		{"crash-after-commit", "examples/create-subaccount.json", "scenarios/subaccount.contract.json"},
	}
	root := filepath.Join("..", "..")
	binDir := t.TempDir()
	name := "fake-bin"
	if runtime.GOOS == "windows" {
		name += ".exe" // Windows looks up only names with a program's extension
	}
	fakeBin := filepath.Join(binDir, name)
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		capPath, contractPath := scenarioArtifacts(tc.scenario)
		if capPath != tc.capability || contractPath != tc.contract {
			t.Fatalf("%s: got (%s, %s), want (%s, %s)", tc.scenario, capPath, contractPath, tc.capability, tc.contract)
		}
		p, err := bindCampaign(t.Context(), root, fakeBin, fakeBin, fakeBin, tc.scenario)
		if err != nil {
			t.Fatalf("bindCampaign(%s): %v", tc.scenario, err)
		}
		if len(p.Files["capability"].SHA256) != 64 || len(p.Files["contract"].SHA256) != 64 {
			t.Fatalf("missing capability/contract hashes for %s: %+v", tc.scenario, p.Files)
		}
	}
}
