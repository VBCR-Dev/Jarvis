package evidence

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/trace"
)

// JournalVerification summarizes the validation of a v1 or v2 events.jsonl file.
type JournalVerification struct {
	SchemaVersion int `json:"schema_version"`
	RecordCount   int `json:"record_count"`
	TimingCount   int `json:"timing_count"`
}

var unredactedSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`AIza[0-9A-Za-z\-_]{20,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]{16,}`),
}

// VerifyJournalFile reads and validates a v1 or v2 events.jsonl file.
func VerifyJournalFile(path string) (JournalVerification, error) {
	f, err := os.Open(path)
	if err != nil {
		return JournalVerification{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, trace.MaxEventsBytes+1)) // the decoder refuses the extra byte
	if err != nil {
		return JournalVerification{}, err
	}
	return VerifyJournalBytes(raw)
}

// VerifyJournalBytes decodes every line of events.jsonl (supporting both legacy
// v1 records without schema_version/timing and v2 records with six-clock timings)
// and verifies that timing durations are valid and timing text is scrubbed.
func VerifyJournalBytes(raw []byte) (JournalVerification, error) {
	records, version, err := trace.DecodeEventsJSONL(raw)
	result := JournalVerification{SchemaVersion: version, RecordCount: len(records)}
	if err != nil {
		return result, err
	}
	for i, rec := range records {
		if rec.Timing == nil {
			continue
		}
		for _, text := range []string{rec.Timing.Action, rec.Timing.Mode, rec.Timing.Label} {
			if hasUnredactedSecret(text) {
				return result, fmt.Errorf("events.jsonl record %d: unredacted secret material in timing field", i+1)
			}
		}
		result.TimingCount++
	}
	return result, nil
}

func hasUnredactedSecret(text string) bool {
	if text == "" {
		return false
	}
	for _, re := range unredactedSecretPatterns {
		if re.MatchString(text) {
			return true
		}
	}
	return strings.Contains(text, "BEGIN PRIVATE KEY")
}
