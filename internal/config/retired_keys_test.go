package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An older config.toml may hold keys that nothing reads any more. Load records
// them so that boot can say they are ignored, whatever values they hold, and
// the next save leaves them out of the file, with a section that held nothing
// else.
//
// Mutants: retiredKeysIn returning nothing (the keys go unreported); any one
// name taken off retiredKeys (reported as unknown instead); a retired key back
// in the struct (the save writes it again, and its value can be refused).
func TestRetiredKeysAreReportedAndDroppedOnSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `
[downloader]
segment_workers = 4
po_token = "abc"
visitor_data = "xyz"

[bgutils]
use_sidecar = false

[memory]
go_soft_limit_mb = 300
sidecar_soft_limit_mb = 600
sidecar_hard_limit_mb = 512

[connectivity]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bgutils.use_sidecar",
		"downloader.po_token", "downloader.visitor_data",
		"memory.sidecar_soft_limit_mb", "memory.sidecar_hard_limit_mb",
	}
	if !slices.Equal(cfg.IgnoredOnLoad, want) {
		t.Errorf("IgnoredOnLoad = %q, want %q", cfg.IgnoredOnLoad, want)
	}
	if len(cfg.UnknownOnLoad) != 0 || len(cfg.NormalizedOnLoad) != 0 {
		t.Errorf("retired keys were reported a second time: unknown %q, corrected %q", cfg.UnknownOnLoad, cfg.NormalizedOnLoad)
	}
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"po_token", "visitor_data", "bgutils", "use_sidecar", "sidecar_soft_limit_mb", "sidecar_hard_limit_mb"} {
		if strings.Contains(string(saved), key) {
			t.Errorf("the saved file still carries %s", key)
		}
	}
	again, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.IgnoredOnLoad) != 0 {
		t.Errorf("a file without retired keys recorded %q", again.IgnoredOnLoad)
	}
	if again.Downloader.SegmentWorkers != 4 || again.Memory.GoSoftLimitMB != 300 {
		t.Errorf("segment_workers = %d and go_soft_limit_mb = %d after the save, want 4 and 300: the keys beside the retired ones must stay",
			again.Downloader.SegmentWorkers, again.Memory.GoSoftLimitMB)
	}
}

// The Docker image wrote an empty [bgutils] into every config.toml that it
// seeded. The operator has set nothing there, so nothing is said about it. A
// key in it that never existed is still a mistake and is named.
//
// Mutants: bgutils taken off legacyKeys (the section is reported as unknown);
// unknownKeysIn passing over what stands in a known old section.
func TestAnEmptyRetiredSectionIsNotReported(t *testing.T) {
	cfg := loadBody(t, "[memory]\n\n[bgutils]\n\n[connectivity]\n")
	if len(cfg.UnknownOnLoad) != 0 || len(cfg.IgnoredOnLoad) != 0 {
		t.Errorf("an empty [bgutils] is reported: unknown %q, ignored %q", cfg.UnknownOnLoad, cfg.IgnoredOnLoad)
	}
	cfg = loadBody(t, "[bgutils]\nuse_sidcar = false\n")
	if want := []string{"bgutils.use_sidcar"}; !slices.Equal(cfg.UnknownOnLoad, want) {
		t.Errorf("UnknownOnLoad = %q, want %q", cfg.UnknownOnLoad, want)
	}
}

// A file from before [memory] or [connectivity] existed gets the section at the
// start (NeedsAutoPersist), so that the operator finds its values there. A
// section that no save writes must not be treated so: the file would lack it for
// good and be rewritten at every start.
//
// Mutants: a check for [bgutils] in loadFromFile (the first row); the check for
// either of the other two dropped (its row).
func TestWhichMissingSectionsAreWrittenAtStart(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"neither is missing", "[memory]\n\n[connectivity]\n", false},
		{"no [memory]", "[connectivity]\n", true},
		{"no [connectivity]", "[memory]\n", true},
	} {
		if got := loadBody(t, tc.body).NeedsAutoPersist; got != tc.want {
			t.Errorf("%s: NeedsAutoPersist = %v, want %v", tc.name, got, tc.want)
		}
	}

	// What a save writes needs no second one.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(Defaults(), path); err != nil {
		t.Fatal(err)
	}
	saved, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.NeedsAutoPersist {
		t.Error("a file that Save wrote is rewritten at the next start")
	}
}
