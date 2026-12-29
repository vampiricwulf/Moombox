package cipher

import "testing"

func TestStsRegex(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		// Inputs include the surrounding object-literal boundaries because
		// stsRegex now requires `,` or `{` before and `,` or `}` after to
		// avoid false matches inside comments / strings (audit D3).
		{`{signatureTimestamp:19850,`, "19850"},
		{`,sts:20123}`, "20123"},
		{`,signatureTimestamp: 20456,`, "20456"},
	}

	for _, tt := range tests {
		m := stsRegex.FindStringSubmatch(tt.input)
		if m == nil {
			t.Errorf("no match for %q", tt.input)
			continue
		}
		if m[1] != tt.expected {
			t.Errorf("expected %q, got %q for input %q", tt.expected, m[1], tt.input)
		}
	}
}

type testLogger struct{}

func (testLogger) Debug(string, ...any) {}
func (testLogger) Info(string, ...any)  {}
func (testLogger) Warn(string, ...any)  {}
func (testLogger) Error(string, ...any) {}
