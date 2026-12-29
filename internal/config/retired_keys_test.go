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
// nobody's choice, so its key is passed over without a word. Any other value is
// named, one of the wrong type too. Moombox never wrote a po_token by itself, so an
// empty one is somebody's doing as well.
//
// Mutants: the value not looked at (the untouched rows name all three keys); only
// the last defaults taken for Moombox's own (the row of 2.6.20); one list of values
// for both limits (the row of the swapped ones); the limits written as int, which
// TOML does not decode to (every untouched row).
func TestARetiredKeyThatNobodyChangedIsPassedOver(t *testing.T) {
	const useSidecar, soft, hard = "bgutils.use_sidecar", "memory.sidecar_soft_limit_mb", "memory.sidecar_hard_limit_mb"
	saved := func(useSidecar string, soft, hard int) string {
		return fmt.Sprintf("[bgutils]\nuse_sidecar = %s\n\n[memory]\nsidecar_soft_limit_mb = %d\nsidecar_hard_limit_mb = %d\n", useSidecar, soft, hard)
	}
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"untouched", saved("true", 200, 512), nil},
		{"untouched since 2.6.20", saved("true", 100, 256), nil},
		{"the switch changed", saved("false", 200, 512), []string{useSidecar}},
		{"the soft limit changed", saved("true", 300, 512), []string{soft}},
		{"the hard limit changed", saved("true", 200, 1024), []string{hard}},
		{"the soft limit untouched, the others changed", saved("false", 200, 1024), []string{useSidecar, hard}},
		{"the limits swapped", saved("true", 512, 200), []string{soft, hard}},
		{"a limit switched off", saved("true", 0, 512), []string{soft}},
		{"a text for the switch", saved(`"yes"`, 200, 512), []string{useSidecar}},
		{"empty texts", "[downloader]\npo_token = \"\"\nvisitor_data = \"\"\n", []string{"downloader.po_token", "downloader.visitor_data"}},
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

// The struct decode matches names in any letter case, so a key that it once took
// worked in every spelling. It is retired in every spelling too: passed over when
// nobody has changed it, named when somebody has, and never called unknown. The
// name is the one that the documentation has.
//
// Mutants: the section, or the key, compared as spelt in retiredKeysIn (a changed
// one goes unnamed); legacyKeys looked up as spelt (all of them are unknown); only
// the first spelling looked at (the row with three).
func TestRetiredKeysAreKnownInAnyLetterCase(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		ignored, unknown []string
	}{
		{"untouched", "[BgUtils]\nUse_Sidecar = true\n\n[Memory]\nSidecar_Soft_Limit_MB = 200\nSIDECAR_HARD_LIMIT_MB = 512\n", nil, nil},
		{"changed", "[BGUTILS]\nuse_sidecar = false\n\n[memory]\nSidecar_Soft_Limit_MB = 300\n", []string{"bgutils.use_sidecar", "memory.sidecar_soft_limit_mb"}, nil},
		{"changed in one of three spellings", "[BGUTILS]\nuse_sidecar = true\n\n[BgUtils]\nuse_sidecar = false\n\n[bgutils]\nuse_sidecar = true\n", []string{"bgutils.use_sidecar"}, nil},
		{"an empty section", "[BgUtils]\n", nil, nil},
		{"a key dropped without a word", "[Downloader]\nPot_Provider_URL = \"http://127.0.0.1:4416\"\n", nil, nil},
		{"a mistake in an old section", "[BgUtils]\nUse_Sidcar = false\n", nil, []string{"BgUtils.Use_Sidcar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadBody(t, tc.body)
			if !slices.Equal(cfg.IgnoredOnLoad, tc.ignored) {
				t.Errorf("IgnoredOnLoad = %q, want %q", cfg.IgnoredOnLoad, tc.ignored)
			}
			if !slices.Equal(cfg.UnknownOnLoad, tc.unknown) {
				t.Errorf("UnknownOnLoad = %q, want %q", cfg.UnknownOnLoad, tc.unknown)
			}
		})
	}
}

// The default of a retired key can have been a list. TOML decodes one to a []any,
// which == cannot compare: it would panic at every start.
//
// Mutants: the values compared with == (the panic); every list taken for the
// default (the second row).
func TestARetiredKeyWhoseDefaultWasAList(t *testing.T) {
	was := retiredKeys
	t.Cleanup(func() { retiredKeys = was })
	retiredKeys = map[string][]retiredKey{"connectivity": {{"targets", []any{[]any{"a:443", "b:443"}}}}}
	for body, want := range map[string][]string{
		"[connectivity]\ntargets = [\"a:443\", \"b:443\"]\n": nil,
		"[connectivity]\ntargets = [\"a:443\"]\n":            {"connectivity.targets"},
	} {
		if got := loadBody(t, body).IgnoredOnLoad; !slices.Equal(got, want) {
			t.Errorf("%sIgnoredOnLoad = %q, want %q", body, got, want)
		}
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
