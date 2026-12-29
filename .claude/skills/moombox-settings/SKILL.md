---
name: moombox-settings
description: Use when adding, modifying, or renaming a configuration setting — covers config struct, defaults, validation, API, Web UI, TUI, hot-reload, and migration
---

# Settings Workflow

Adding a setting touches 7+ files across config, API, Web UI, TUI, and the docs site. Missing any step means an incomplete or broken feature.

## Checklist

Complete in order — later steps depend on earlier ones.

### 1. Config Struct
`internal/config/types.go` — Add field to the appropriate nested struct with TOML and JSON tags.
```go
SomeSetting string `toml:"some_setting" json:"some_setting"`
```
- Use `*int`/`*string` for optional fields with `omitempty`
- Use `json:"-"` to exclude from API responses (e.g., password hashes)
- Use `FlexDuration` for time-based settings (supports both numeric and duration string parsing like `"10m"`, `"7d"`)

### 2. Default Value
`internal/config/config.go` → `Defaults()` — Set the default value. For FlexDuration: `FlexDuration{Value: 10}`.
- A default that differs by CPU architecture goes through `platformDefaults(goarch)` in the same file — arm64-motivated caps only (ruling R3: "any future cap whose value was picked for arm's memory belongs here"). `goarch` is a parameter, not `runtime.GOARCH` read inline, so both branches are testable on one host.
- Not every field needs an entry here: `network.public_url` has none because `""` is both its zero value and its documented "unset" state, and `loadFromFile` decodes over `Defaults()` — the same fact step 9's "no migration" rests on for a key like this.

### 3. Config Validation
`internal/config/config.go` → `validateOrNormalize(cfg, reportOnly)` — Add bounds checking, enum validation, or path sanitization. It is the one implementation behind two entry points (DECISIONS #9): `Validate(cfg)` (`reportOnly=true`) reports issues without mutating, and `Normalize(cfg)` (`reportOnly=false`) replaces the offending field with its default. Load normalises; Save validates first and refuses to write a failing config.

### 4. API Validation
`internal/web/routes/config_routes.go` → `validateConfigUpdates()` — Validate the field from API input. Returns `map[string]string` of field→error mappings (e.g., `"network.port": "must be 1-65535"`). Must match constraints from step 3.

### 5. API Application
`internal/web/routes/config_routes.go` → `applyConfigUpdates()` — Apply the field from the snake_case update map to the config struct. Only explicitly allowlisted fields are applied.
- FlexDuration fields: accept both `float64` and `string`, call `config.ParseFlexDuration()`
- Pointer optionals: handle nil vs zero (can set to `&value` or `nil`)

### 6. Web UI
`web/public/modules/settings.js`:
- Add Shoelace input element with `cfg-` prefixed ID (e.g., `cfg-log-max-files`)
- Populate in `populateConfigForm()`
- Read it in `_gatherFormFields()` as a `"section.key"` entry (`undefined` when there is nothing to send). A save sends only the fields whose value differs from the one the form was filled with (`editedSettingsPayload` against `_formBaseline`), nested by section — so a field missing from the map is silently never saved, and a dashboard save leaves every field it did not edit to the server's live value
- Listen for `sl-change`/`sl-input` events for dirty tracking
- If restart required: add `{ path, id }` entry to `RESTART_REQUIRED_FIELDS` array

### 7. TUI Settings
`internal/tui/settings.go`:
- Add `fieldDef` to the appropriate section with type (`fieldText`, `fieldNumber`, `fieldToggle`, or `fieldCycle`)
- Add loading logic in `loadSettingsValues()` — for FlexDuration use `.Minutes()` or `.Days()`, for pointers default to sensible value when nil
- Add the field's check to `validateSettingsValues()` (a FlexDuration goes in its float table, whose parsed value lands in `settingsParsed`) and its case to `writeSettingsField()` — for FlexDuration wrap back: `FlexDuration{Value: p.flex[key]}`, for booleans check `== "Yes"`. A save writes only the fields the operator edited, over the live config (`applyValues()`), so a field with no write case is silently never saved; `TestEverySettingsFieldIsWritable` fails for one
- The field is drawn below 60x20 too, by the bare form (`internal/tui/settings_bare.go`), from the same `fieldDef`: nothing to add there, but keep its label distinct from its section's other labels in their first twenty cells (`TestBareSettingsLabelsStayDistinct`), and write its `help` so the first 30 cells say what matters, since that is all a 30x6 terminal shows of it

### 8. Hot-Reload (if runtime-changeable)
Fifteen callbacks on `ConfigRoutesCallbacks` (`internal/web/routes/config_routes.go`) support hot-reload; everything else requires restart:
- `OnLogLevelChange(level)` → `log.SetLevel()`
- `OnMaxParallelChange(n)` → `dlWorker.SetParallelDownloads()`
- `OnHideFinishedAgeChanged()` → re-broadcasts the job list
- `OnChannelChange()` → `kickMonitors` to re-evaluate channels
- `OnMonitorIntervalChange()` → `kickMonitors` (a changed `feed_check_interval`, `decapi_check_interval` or `twitch_check_interval`; not called when the save also carried channels)
- `OnActivePlatformsChange()` → `activePlatformsChanged` (the platforms whose cookie indicators show changed): nudges every open dashboard (`status_changed`) and re-sends the TUI's cookie status; the TUI's own save nudges the dashboards from its `OnSaveConfig` block
- `OnDiskSettingsChange()` → `requestDiskRecheck` (`disk.disk_warn_percent`, `disk.disk_critical_percent`, `paths.output_directory` or `paths.staging_directory` changed)
- `OnSegmentWorkersChange(n)` → `warnSegmentWorkers` (the high-value warning boot logs)
- `OnNotificationsChange()` → `notifyMgr.Reload()` — the notification targets follow the save; it also fires for a `network.public_url` change, and the per-target `enabled`/`mention`/`mention_events`/`mode` keys all hot-reload through it too (the restart list stays at 15)
- `OnGoSoftLimitChange(mb)` → `debug.SetMemoryLimit` (0 restores the boot limit)
- `OnTrustForwardedProtoChange(trust)` → the `internal/web` atomic flag
- `OnFfmpegPathChange(path)` → `applyFfmpegPath` (`cmd/moombox/hot_reload.go`): `SetFfmpegPath` on the trim service and the download worker
- `OnReorderBudgetChange(downloaderCfg)` → `runState.applyReorderBudget`
- `OnKeepAwakeChange(on)` → `runState.applyKeepAwake` (`downloader.keep_awake`, Windows only: the TUI save calls the same method; a Windows-only setting says "Windows only" in its Web label and "(Windows)" in its TUI label, and its help says it has no effect on Linux)
- `OnLatencyBackfillChange(on)` → `runState.applyLatencyBackfill` (`monitors.latency_backfill`): wakes the latency-mode backfill, which reads the key itself before every request; the TUI save calls the same method on every save

`applyReorderBudget` (`cmd/moombox/hot_reload.go`) is the model for a process-wide value: ONE method reached from all three entry points — `initServices` at boot, this PUT callback, and the TUI's `OnSaveConfig` hot-reload block — so the number never travels through `engine.DownloaderOptions` or the worker's per-job call sites.

To add: wire the callback in `ConfigRoutesCallbacks` and connect it in `cmd/moombox`.

### 8b. Config-file-only keys
Some keys are deliberately `config.toml`-only: no Settings row in either UI, absent from both restart lists, documented in `config.example.toml` and the `data-and-storage.md` table, and no `applyConfigUpdates` arm (so a Settings save from either UI leaves them as loaded — `PUT /api/config` merges per key, and a hand-crafted PUT cannot set them either). Each one is a recorded owner ruling, never a shortcut:
- `downloader.progress_interval_ms` (default 16, min 1 — snapshotted per job start)
- `cookies.dpapi_profile_dir` (re-read on every DPAPI pass)

### 9. Config Migration (if renaming/moving)
`internal/config/config.go` → `migrateOldFormat()` — Non-destructive: only applies when new section doesn't exist. Converts legacy field to current location.
- Add every key the migration reads from the raw map to `legacyKeys` (same file). A key in the file that the struct does not decode and `legacyKeys` does not name is logged at boot as not recognised (`UnknownOnLoad`); `TestLegacyKeysAreNotReportedUnknown` holds every entry.
- Removing a released key without a migration: add it to `legacyKeys` too (silent), or to `retiredKeys` when the operator should be told it is no longer used. There, give it the default of every release that had it (look through the tags): every saved file holds one, and only another value is worth a word.

### 10. Docs site reference
Every key has one heading on the GitHub Pages site, under `docs-site/docs/configuration/`, written as its dotted path in backticks (`### `downloader.segment_workers``; arrays of tables take `[]`: `### `channels[].archive_slots``). Give its default, range, when it takes effect and where it sits in each UI, then what it does. `TestSettingsReferenceCoversEveryConfigKey` (`internal/docs/settings_reference_test.go`) fails when a key has no heading, a heading names a key that is gone, or a key is documented twice — so a rename moves the heading too. Format: `docs-site/CONTRIBUTING-DOCS.md`.

## Restart-Required Fields

Both UIs check if changed fields require restart. The two lists are `RESTART_REQUIRED_FIELDS` (`web/public/modules/settings.js`) and `restartRequiredKeys` (`internal/tui/settings.go`), pinned equal by `TestRestartRequiredListsAgree`. Current list (15): `network.{port,network_access,https_enabled,tls_cert_path,tls_key_path}`, `paths.{database_path,log_file_path}`, `logs.{log_max_file_size,log_max_files}`, `cookies.{cookie_file,refresh_interval,auto_enabled,browser_profile_dir}`, `connectivity.probe_targets`, `twitch.client_id`.

## Common Mistakes

- Forgetting `applyConfigUpdates()` — field validates but never persists
- Adding to Web UI but not TUI (or vice versa) — breaks dual-UI parity
- Web/Go/TUI validation constraints out of sync — inconsistent error behavior
- Not adding to `RESTART_REQUIRED_FIELDS` for fields that need restart
- Missing default in `Defaults()` — zero value may cause unexpected behavior
- Using raw `int` for a time-based field instead of `FlexDuration`
- No heading for the key under `docs-site/docs/configuration/` — `go test ./internal/docs/` fails
