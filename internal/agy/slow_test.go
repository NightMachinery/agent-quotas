package agy

import "testing"

// A window with no reset scheduled comes back with an empty reset: unknown,
// not a failed read (which kept a days-old cache in place).
func TestParseUsageEmptyReset(t *testing.T) {
	out := "Gemini\t5h\t100%\t\nGemini\tweekly\t100%\t2026-12-17T08:00:00Z\n"
	rows, err := parseUsage(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ResetsAt != 0 || rows[1].ResetsAt == 0 {
		t.Fatalf("rows: %+v", rows)
	}
	if _, err := parseUsage("Gemini\t5h\t100%\tsoon\n"); err == nil {
		t.Fatal("an unparsable reset passed")
	}
}
