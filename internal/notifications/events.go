package notifications

// EventGroup names a set of related notification events for UI display.
// The Go registry here is the canonical vocabulary — the TUI derives its
// filter editor directly from EventGroups, and the web UI keeps a mirrored
// copy (web/public/modules/settings.js NOTIFICATION_EVENT_GROUPS) that
// carries display labels the Go side doesn't need. When adding an event:
// add it here, mirror it in settings.js, and document it in
// docs/spec/operations.md's event table.
type EventGroup struct {
	Name   string
	Events []string
}

// EventGroups is the canonical notification event vocabulary. Every Event
// string passed to Manager.Send MUST appear here: targets with an event
// filter treat the list as an allowlist, and the UIs' edit-save paths
// rebuild a target's Events strictly from this vocabulary — an
// unregistered event is silently unfilterable AND stripped from
// hand-edited configs on the next UI save.
var EventGroups = []EventGroup{
	{"Job Lifecycle", []string{"found", "added", "scheduled", "rescheduled", "downloading", "quality_split", "gap_split", "live_edge", "muxing", "finished", "error", "cancelled", "auth", "auth_recovered"}},
	// connectivity_restored fires the post-restore "Outage Alert" (start/
	// end/duration). There is deliberately NO connectivity_lost event: a
	// lost-connectivity webhook has no connectivity to deliver over, so the
	// restore-time alert carries the whole story. (The key was removed from
	// this vocabulary in v2.8; stale configs listing it warn at startup and
	// the UIs strip it on their next save — the designed cleanup path.)
	//
	// connectivity_pause was retired for the SAME reason and by the same
	// reading, one release later: it was sent while the machine was offline,
	// so the sender's three attempts and ~7 s of backoff delivered it only
	// when the outage was shorter than the send. connectivity_resume now
	// carries the pause instant and the outage duration. Unlike
	// connectivity_lost, the retired key is ALIASED (below) rather than simply
	// dropped, so a filter naming it keeps receiving the folded embed instead of
	// going silent through every outage. The alias is permanent (owner ruling
	// R2-N3).
	{"Connectivity", []string{"connectivity_resume", "connectivity_split", "connectivity_restored"}},
	{"Trim", []string{"trim_created", "trim_deleted", "trim_error"}},
	// captcha_required is the YouTube session's captcha spell, told once a
	// spell however many jobs it refuses (worker.captchaAlert), and its close
	// ("YouTube Captcha Cleared"), sent on the same event when a fetch is
	// answered again, so a filter naming it receives both.
	{"System", []string{"disk_warning", "disk_critical", "disk_ok", "update_available", "update_applied", "update_failed", "crash_recovered", "channel_unhealthy", "channel_healthy", "sidecar_down", "sidecar_restored", "captcha_required"}},
}

// KnownEvents is the flat membership set derived from EventGroups, PLUS every
// retired key an alias still maps onto.
//
// NewManager warns when a configured Events filter names an event outside this
// set (a typo would otherwise silently filter forever) — but a retired key in a
// config is not a typo, it is a filter Moombox itself told the operator to
// write, and it still works through the alias. Warning about it at every
// startup until they happen to re-save their settings would be noise about our
// own migration.
var KnownEvents = func() map[string]bool {
	m := make(map[string]bool)
	for _, g := range EventGroups {
		for _, e := range g.Events {
			m[e] = true
		}
	}
	for _, legacy := range eventAliases {
		m[legacy] = true
	}
	return m
}()

// eventAliases maps a NEWER, more specific event name to the OLDER, broader
// name it split from. A target whose allowlist contains the older name also
// receives the newer event, so existing filters keep working across the
// split (e.g. a "disk_warning" filter still receives "disk_critical"
// alerts — silently losing the MORE urgent alert after an upgrade would be
// the worst possible migration behavior).
//
// The same table serves a second idiom: RETIREMENT. When an event is folded
// into another and its key disappears from EventGroups, the retired key goes
// in as the alias VALUE and the survivor as the KEY, so a filter still naming
// the retired one receives the folded embed instead of going silent. Like a
// split entry, a retirement entry is permanent (owner ruling R2-N3): a config
// that names the retired key keeps working for as long as it exists.
//
// A third idiom: the CLOSE. A recovery key (e.g. "disk_ok") is aliased to the
// alert it ends, so a target that already filters the alert also receives the
// close without a config edit, and a target that wants only the all-clear can
// subscribe to the close alone. Like a split, a close entry is permanent — the
// pairing is the point, not a migration to expire.
var eventAliases = map[string]string{
	"disk_critical": "disk_warning",
	// C8: the pause embed was undeliverable by construction (it was sent
	// during the outage it reported), so the resume embed now carries the
	// pause instant and the duration. A target that filtered on the pause key
	// keeps receiving that folded embed. This entry is PERMANENT (owner ruling
	// R2-N3): it was first written as a migration to delete one release later,
	// and the owner ruled that a filter naming the retired key keeps working.
	// Do not delete it.
	"connectivity_resume": "connectivity_pause",
	// The recovery halves. Each close is its own key, so a target can
	// subscribe to the all-clear alone; the alias means a target that already
	// filters the ALERT receives its close without a config edit, which is
	// the whole point of an incident having an end (§0 ruling).
	"disk_ok":          "disk_warning",
	"channel_healthy":  "channel_unhealthy",
	"sidecar_restored": "sidecar_down",
	// "Authentication Recovered" and "Parked Jobs Re-evaluated" sent the
	// alert's own key, so wherever auth was mention-eligible — it is in the
	// default six — the recovery pinged the role like the failure did.
	"auth_recovered": "auth",
}

// closeEvents names the CLOSE entries of eventAliases. A close follows its
// alert's DELIVERY filter but not its MENTION (mentionFor): a ping exists to
// get someone to act, and an all-clear asks nothing of anyone. Following the
// alias there would ping the role for "YouTube Tokens Working Again" under the
// default mention set, which holds sidecar_down, and for disk_ok /
// channel_healthy wherever their alert is mention-eligible. A target that
// wants a close pinged names it in mention_events itself.
var closeEvents = map[string]bool{
	"disk_ok":          true,
	"channel_healthy":  true,
	"sidecar_restored": true,
	"auth_recovered":   true,
}

// AliasOf returns the older, broader event a newer key splits from, or "" when
// the key stands alone. Exported for the vocabulary parity test, which is the
// only thing outside this package that needs to see the mapping — the filter
// itself applies it internally.
func AliasOf(event string) string { return eventAliases[event] }

// IDLabel returns the embed field name for a job's platform ID: Twitch
// broadcasts/VODs carry stream IDs, everything else video IDs. Centralized
// because worker, routes, and cmd emit the same field and previously
// disagreed on the label for Twitch jobs.
func IDLabel(platform string) string {
	if platform == "twitch" {
		return "Stream ID"
	}
	return "Video ID"
}
