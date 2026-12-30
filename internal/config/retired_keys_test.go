package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An older config.toml may hold keys that nothing reads any more. Load records
// those that somebody has set, so that boot can say they are ignored, whatever
// they are set to, and the next save leaves them out of the file, with a
// section that held nothing else.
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
sidecar_hard_limit_mb = 500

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

// Every file that an older version saved holds all the keys of that version, with
// its defaults where nobody has changed them. A value that Moombox itself wrote is
// nobody's choice, so its key is passed over without a word, and so is the empty
// [bgutils] that the Docker image wrote. Any other value is named. Moombox never
// wrote a po_token by itself, so an empty one is somebody's doing as well. The
// decode took a key in any letter case, so each of them can stand there like that.
//
// Mutants: the value not looked at (the untouched rows name all three keys); only
// the last defaults taken for Moombox's own (the row of 2.6.20); bgutils taken off
// legacyKeys (the empty section is unknown); a name compared as spelt (the last two
// rows).
func TestARetiredKeyThatNobodyChangedIsPassedOver(t *testing.T) {
	const useSidecar, soft, hard = "bgutils.use_sidecar", "memory.sidecar_soft_limit_mb", "memory.sidecar_hard_limit_mb"
	saved := func(useSidecar bool, soft, hard int) string {
		return fmt.Sprintf("[bgutils]\nuse_sidecar = %t\n\n[memory]\nsidecar_soft_limit_mb = %d\nsidecar_hard_limit_mb = %d\n", useSidecar, soft, hard)
	}
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"untouched", saved(true, 200, 512), nil},
		{"untouched since 2.6.20", saved(true, 100, 256), nil},
		{"the soft limit untouched, the others changed", saved(false, 200, 1024), []string{useSidecar, hard}},
		{"empty texts", "[downloader]\npo_token = \"\"\nvisitor_data = \"\"\n", []string{"downloader.po_token", "downloader.visitor_data"}},
		{"an empty section", "[bgutils]\n", nil},
		{"in other letters, untouched", "[BgUtils]\nUse_Sidecar = true\n\n[Memory]\nSidecar_Soft_Limit_MB = 200\n", nil},
		{"in other letters, changed", "[BGUTILS]\nuse_sidecar = false\n\n[memory]\nSidecar_Soft_Limit_MB = 300\n", []string{useSidecar, soft}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadBody(t, tc.body)
			if !slices.Equal(cfg.IgnoredOnLoad, tc.want) {
				t.Errorf("IgnoredOnLoad = %q, want %q", cfg.IgnoredOnLoad, tc.want)
			}
			if len(cfg.UnknownOnLoad) != 0 || len(cfg.NormalizedOnLoad) != 0 {
				t.Errorf("reported in another list: unknown %q, corrected %q", cfg.UnknownOnLoad, cfg.NormalizedOnLoad)
			}
		})
	}
}

// A file that lacks a section which loadFromFile looks for is written anew at the
// start (NeedsAutoPersist). One that no save writes must not be looked for: the
// file would lack it for good and be written at every start.
//
// Mutant: a check for [bgutils] in loadFromFile.
func TestAFileThatSaveWroteIsNotWrittenAtStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(Defaults(), path); err != nil {
		t.Fatal(err)
	}
	saved, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.NeedsAutoPersist {
		t.Error("the file is written again at the next start")
	}
}
