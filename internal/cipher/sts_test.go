package cipher

import "testing"

func TestStsRegex(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{`{signatureTimestamp:19850,`, "19850"},
		{`,sts:20123}`, "20123"},
		{`,signatureTimestamp: 20456,`, "20456"},
		// Only a property of an object counts, and only with a number like this one.
		{`// signatureTimestamp: 19850, see below`, ""},
		{`{hosts:20123}`, ""},
		{`{sts:20123.5}`, ""},
	} {
		got := ""
		if m := stsRegex.FindStringSubmatch(tt.input); m != nil {
			got = m[1]
		}
		if got != tt.want {
			t.Errorf("%q gives %q, want %q", tt.input, got, tt.want)
		}
	}
}

type testLogger struct{}

func (testLogger) Debug(string, ...any) {}
func (testLogger) Info(string, ...any)  {}
func (testLogger) Warn(string, ...any)  {}
func (testLogger) Error(string, ...any) {}
