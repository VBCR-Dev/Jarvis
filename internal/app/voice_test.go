package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestRecordLiveUsageMetersAudioAndVideoTokensInLedger(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	ledger, err := openCampaignLedger(ctx, root)
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}

	usage := LiveMediaUsage{
		TextInputTokens:   10,
		TextOutputTokens:  20,
		AudioInputTokens:  100,
		AudioOutputTokens: 50,
		VideoInputTokens:  40,
	}
	wantCharge := int64(10)*campaignLedgerPrices.Input +
		int64(20)*campaignLedgerPrices.Output +
		int64(100)*campaignLiveAudioInputRate +
		int64(50)*campaignLiveAudioOutputRate +
		int64(40)*campaignLiveVideoInputRate

	settled, err := RecordLiveUsage(ctx, ledger, "gemini-2.5-flash-native-audio-preview", "live-sess-1", usage)
	if err != nil {
		t.Fatalf("RecordLiveUsage: %v", err)
	}
	if settled != wantCharge {
		t.Fatalf("settled = %d nano-USD, want %d", settled, wantCharge)
	}

	report, err := InspectCampaignBudget(ctx, root)
	if err != nil {
		t.Fatalf("InspectCampaignBudget: %v", err)
	}
	if report.SpentNanoUSD != wantCharge {
		t.Fatalf("ledger SpentNanoUSD = %d, want %d", report.SpentNanoUSD, wantCharge)
	}
}

func TestVoiceAdmitEnforcesOpHumanOnlyBoundaries(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	// Human-only ops must always be refused for voice-triggered actions.
	humanOnlyOps := []string{
		"jarvis.catalog.promote",
		"jarvis.inputs.put",
		"jarvis.inputs.get",
		"jarvis.run.act",
		"jarvis.run.takeover",
		"jarvis.key.set",
		"jarvis.voice.start",
	}
	for _, op := range humanOnlyOps {
		refusal := a.AdmitVoiceOp(op, json.RawMessage(`{}`))
		if refusal == nil {
			t.Errorf("AdmitVoiceOp(%q) admitted, want refusal", op)
			continue
		}
		if refusal.Code != ErrAgentRefused {
			t.Errorf("AdmitVoiceOp(%q) code = %q, want %q", op, refusal.Code, ErrAgentRefused)
		}
	}

	// Unsafe run.control kind ("approve") must also be refused.
	if refusal := a.AdmitVoiceOp("jarvis.run.control", json.RawMessage(`{"run_id":"r1","control":{"kind":"approve"}}`)); refusal == nil || refusal.Code != ErrAgentRefused {
		t.Errorf("AdmitVoiceOp(approve control) = %+v, want E_AGENT_REFUSED", refusal)
	}

	// Read-only agent op is admitted.
	if refusal := a.AdmitVoiceOp("jarvis.budget.get", json.RawMessage(`{}`)); refusal != nil {
		t.Errorf("AdmitVoiceOp(jarvis.budget.get) refused: %+v", refusal)
	}
}

func TestTranscribeLocalScrubsCredentials(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	secretValue := "synthetic-gemini-secret-value-987654321"
	a.credentials.Set("gemini", credentials.NewSecret(secretValue, "test"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "my key is " + secretValue + " please check balance",
		})
	}))
	defer srv.Close()

	pcm := make([]byte, 320)
	text, err := a.TranscribeLocal(context.Background(), VoiceTranscribeRequest{
		PCMBase64:   base64.StdEncoding.EncodeToString(pcm),
		SampleRate:  16000,
		LoopbackURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("TranscribeLocal: %v", err)
	}
	if strings.Contains(text, secretValue) {
		t.Fatalf("transcript leaked credential: %q", text)
	}
	if !strings.Contains(text, "please check balance") {
		t.Fatalf("unexpected redacted transcript: %q", text)
	}
}
