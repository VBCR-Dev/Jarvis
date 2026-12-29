package evidence

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// JournalVerification summarizes the validation of a v1 or v2 events.jsonl file.
type JournalVerification struct {
	SchemaVersion int      `json:"schema_version"`
	RecordCount   int      `json:"record_count"`
	TimingCount   int      `json:"timing_count"`
	Issues        []string `json:"issues,omitempty"`
}

var unredactedSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`AIza[0-9A-Za-z\-_]{20,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-]{16,}`),
}

// VerifyJournalFile reads and validates a v1 or v2 events.jsonl file.
func VerifyJournalFile(path string) (JournalVerification, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return JournalVerification{}, err
	}
	return VerifyJournalBytes(raw)
}

// VerifyJournalBytes decodes every line of events.jsonl (supporting both legacy
// v1 records without schema_version/timing and v2 records with six-clock timings)
// and verifies that timing durations are valid and timing text is scrubbed.
func VerifyJournalBytes(raw []byte) (JournalVerification, error) {
	result := JournalVerification{SchemaVersion: computer.RecordSchemaV1}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	lineNo := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		lineNo++
		var rec computer.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return result, fmt.Errorf("events.jsonl line %d: %w", lineNo, err)
		}
		switch rec.SchemaVersion {
		case 0, computer.RecordSchemaV1:
			// Legacy v1 record.
		case computer.RecordSchemaV2:
			result.SchemaVersion = computer.RecordSchemaV2
		default:
			return result, fmt.Errorf("events.jsonl line %d: unsupported schema_version %d", lineNo, rec.SchemaVersion)
		}
		if rec.Timing != nil {
			if rec.SchemaVersion != computer.RecordSchemaV2 {
				return result, fmt.Errorf("events.jsonl line %d: timing payload requires schema_version 2", lineNo)
			}
			if err := rec.Timing.Validate(); err != nil {
				return result, fmt.Errorf("events.jsonl line %d: %w", lineNo, err)
			}
			for _, text := range []string{rec.Timing.Action, rec.Timing.Mode, rec.Timing.Label} {
				if hasUnredactedSecret(text) {
					return result, fmt.Errorf("events.jsonl line %d: unredacted secret material in timing field", lineNo)
				}
			}
			result.TimingCount++
		}
		result.RecordCount++
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	if result.RecordCount == 0 {
		return result, errors.New("events.jsonl contains no records")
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
