# Backup Deep Dive

This document is the authoritative deep-dive on the USB backup subsystem implemented in `nixOS-immich-webui`. It covers the architecture, data models, workflow, progress parsing, HTMX polling pattern, eligibility rules, history management, verification options, error handling, tests, and where to find or change relevant code.

Audience: contributors who will modify backup logic, handlers that surface backup status, or operators who want to understand how the backup system behaves.

---

## Goals & Principles

- Reliable, resumable, verifiable backups of:
  - NixOS configuration files and Immich config/database (essential).
  - Photo library (large dataset).
- Non-blocking UI: backups run asynchronously while the web UI remains responsive.
- Observable progress: surface percent + file counts + current file via HTMX-driven polling.
- Safety: prevent concurrent backups, ensure safe unmount, and provide rollback/clear error state.
- Write boundary: only under `<mountpoint>/immich-server-backup/`; resolve the mount point and reject symlinked backup directories before writing.
- Minimal host assumptions: prefer portable commands (rsync, udisksctl) and exFAT as the recommended cross-platform USB filesystem while allowing other supported writable filesystems.

---

## Key Data Structures (conceptual)

- `BackupState`
  - `InProgress` (bool) — whether a backup is active; cleared when status becomes `complete` or `error`
  - `Status` (string) — one of `idle`, `starting`, `preflight`, `mounting`, `configs`, `library`, `parity`, `unmounting`, `complete`, `error`
  - `CurrentStep` (string) — human text describing current action
  - `ProgressPercent` (int) — 0..100 overall progress
  - `TotalFiles` (int64) — expected total file count (from rsync)
  - `ProcessedFiles` (int64) — processed files so far
  - `CurrentFile` (string) — last observed file path
  - `StartTime` (time) — when the operation started
  - `ErrorMessage` (string) — non-empty when `Status == "error"`
  - `VerifyChecksum` (bool) — whether rsync `--checksum` verification is enabled (always true when parity is requested)
  - `ParityRequested` (bool) — whether optional 5% par2 parity for the backup snapshot was requested
  - `ParityStatus` (string) — `not_requested`, `not_run`, `success`, or `failed`
  - `ParityError` (string) — details when `ParityStatus == "failed"`

- `BackupHistoryEntry`
  - `Timestamp`
  - `Status` (`success`|`failed`)
  - `DurationSec`
  - `FilesBackedUp`
  - `TotalSizeMB`
  - `DiskUsed` (identifier)
  - `BackupType` (currently `usb`)
  - `ErrorMessage`
  - `VerifiedChecksum` (bool)
  - `ParityRequested` (bool)
  - `ParityStatus` (`not_requested`|`not_run`|`success`|`failed`)
  - `ParityError` (string, omitted when empty)

The canonical types are defined in `internal/services/backup.go` and persisted to the JSON file referenced by `BackupHistoryFile` (see `internal/config/paths_*`). History entries do not record redundancy percentage/scope; entries written by earlier releases may reflect the predecessor config-only 10% parity, so the history UI labels them generically as `✓ generated` rather than asserting 5% full-snapshot coverage.

---

## High-level Backup Workflow

1. User requests a backup via the UI (`POST /backup`). The handler validates the request and disk selection, then asks `BackupService.StartBackup` to atomically claim the single backup slot and launch an asynchronous job. `beginBackup` forces checksum verification (`VerifyChecksum = true`) whenever parity is requested, even if the Verify checkbox was unchecked, so one `--checksum` rsync pass verifies the copy before parity generation. If a backup is already running, the claim fails with `ErrBackupInProgress` and the handler returns a conflict message. History updates are serialized with a mutex.
   - Progressive enhancement: the form has `method="post" action="/backup"`. HTMX submissions receive an inline started/error fragment; non-JS submissions receive a `303 See Other` redirect to `/backupstatus`, which renders a full page that refreshes while a backup is active. The root page includes disk options inline and can refresh them via `/disks` without requiring JavaScript for the basic POST flow.
2. `BackupService` launches a goroutine, sets `BackupState` to `preflight`, checks the selected partition's filesystem type against the allowlist, and validates host sources: library directory, required config files, and the newest DB dump in `/tank/immich/backups` (selected deterministically in Go).
3. The service resolves the disk mount point via `lsblk`, mounts the disk with `udisksctl` only if needed, and remembers whether this run mounted it.
4. Validate the mount point (canonicalize via `filepath.EvalSymlinks`, reject `/`, missing paths, and existing symlinks or non-directories at the backup root, `library/`, and `config/`), reject read-only mounts (`statfs` `ST_RDONLY`) with an actionable error, create the flat backup root `<mountpoint>/immich-server-backup/`, probe writability, and run the space estimate (library size + DB dump/config payload + optional 5% parity reserve + 256 MiB margin vs. available bytes). The estimate is intentionally conservative and reserves the full library size even for repeat backups. If parity is requested, preflight also verifies `par2` (par2cmdline) is available. Any failure unmounts a disk this run mounted, records history once, clears the in-progress claim, and sets error state. No backup directories or files are created on unsupported or read-only targets.
   - After preflight and before any snapshot writes, previously generated root-level parity files (`backup*.par2` and `backup-parity.txt`) are removed so an old set cannot appear to protect the new snapshot. Failure to inspect/remove a managed artifact (including symlinks or non-regular paths) aborts before config/library writes.
5. Config backup phase:
   - Stage in an `os.MkdirTemp` directory (cleaned up on every path).
   - Gather essential files: `nixconfig.json`, `immich-config.json`, and the preflight-selected DB dump.
   - Add supplemental `.nix` files, `docker-compose.yml`, `.env`, and `readme.txt`.
   - Write `config/config-YYYYMMDD-HHMMSS.zip` to a temp file in the target directory and rename it into place.
   - Mark progress 5–10% while moving into this phase.
6. Library backup phase:
   - Use `rsync -a --info=progress2 --delete` to mirror `/tank/immich/library/` into `<BackupRoot>/library/`.
   - If `VerifyChecksum` is true (explicitly requested or forced because parity was requested), include `--checksum` (slower).
   - Map rsync progress to global progress range 10–95%.
   - Parse `--info=progress2` output in real time to extract percent and `to-chk` counts; malformed progress lines are ignored.
   - Capture stderr and include a tail in the returned error and history if rsync fails.
7. Optional parity phase (when requested, runs only after rsync copy/verify exits successfully and before unmount):
   - Scope is this backup snapshot only: every regular file under `<BackupRoot>/library/` plus this run's `config/config-YYYYMMDD-HHMMSS.zip`. No extra tarball is created, historical config zips and symlinks/special files are skipped, and no config-only `.par2` files are generated.
   - A deterministic manifest of slash-separated paths relative to the backup root is built with `Lstat`/`WalkDir`, sorted, and passed to `par2 create -q -r5 @manifest` with the backup root as working directory (no `-n1`). Existing canonical artifacts are refused/removed, output files are checked to be regular files, and parity runs only after rsync succeeds.
   - Redundancy is fixed at 5%. Normally this writes one set at the backup root: `backup.par2` plus `backup.vol*.par2` recovery volume(s).
   - If the snapshot exceeds the safe per-set file count (20,000, kept below par2cmdline's 32,768 source-block limit), the sorted regular files are automatically split into numbered sets (`backup-001.par2`, `backup-002.par2`, …, each with matching `.vol*.par2` files), each at 5%. `backup-parity.txt` is generated with instructions listing every index and the exact verify/repair commands; total parity overhead remains approximately 5%.
   - PAR2 outputs are staged under temporary names in the backup root and validated (regular index plus at least one regular recovery volume per set) before publishing canonical names (volumes first, indexes next, instructions last). Partial staged/published artifacts are cleaned up on failure.
   - Failure policy: if copy/verify succeeded but parity generation failed, the backup history entry stays `Status = success` with `ParityStatus = failed` and `ParityError` populated; the UI shows success with a parity warning because the primary backup artifacts are intact. If the backup fails before parity, requested parity is recorded as `not_run`.
   - Recovery tool links (also in the config zip readme, `backup-parity.txt`, and restore doc): macOS [ModernPAR](https://github.com/smandable/ModernPAR), Windows [MultiPar](https://github.com/Yutaka-Sawada/MultiPar) or [QuickPar](http://quickpar.org.uk/), Linux [par2cmdline](https://github.com/Parchive/par2cmdline).
8. Unmount the disk only if this run mounted it; pre-mounted disks stay mounted. On failure, best-effort unmount runs only for disks mounted by this run and completes before history/error state is published.
9. Update `backup-history.json` atomically, then set `Status = complete` (clearing `InProgress` while preserving parity fields so the completion/parity-warning fragment renders) or `error`. The UI polls the final status, shows the completion result briefly, then resets to `idle` after 2 seconds only if no newer backup has started. Completion/status text labels the live run's parity as 5% snapshot parity; idle history displays a generic `✓ generated` label so older entries from the prior config-only parity scheme are not mislabeled.

---

## Rsync Progress Parsing (practical)

Rsync's `--info=progress2` prints lines like:
"123,456,789  45%  123.45MB/s    0:12:34 (xfr#123, to-chk=456/789)"
- Extract the numeric percent (45%).
- Also parse `to-chk=456/789` to compute processed files = total - remaining.

Strategy:
- Read rsync stdout/stderr line-by-line.
- Use regex to find percentage and `to-chk` tokens.
- Maintain phase mapping:
  - Configs: 0–10% (deterministic steps)
  - Library: map rsync-provided percentage linearly into 10–95%
  - Optional parity sets: 95–98%
  - Finalization/unmount: 98–100% when parity ran, otherwise 95–100%

Edge cases:
- `--checksum` produces much slower output; percent advancement may stall — show "verifying" text and keep file counts fresh.
- If rsync exits with non-zero status, capture stderr and transition to `error`.

---

## HTMX Polling Pattern

Design goals: poll only while backup is active to reduce load.

- Start action response includes an HTMX snippet that triggers polling, e.g. `hx-trigger="load, every 2s"`.
- Poll endpoint: `GET /backupstatus` returns the small HTML fragment or JSON containing `BackupState`.
- When `Status` transitions to `idle` or `complete` or `error`, the returned fragment removes the `hx-trigger`, stopping automatic polling.
- On completion, server can include `hx-trigger="after 3s"` to refresh the UI once more (e.g., to show history).

Implementation notes:
- Handlers must detect HTMX requests and return fragments (partial templates) versus full page responses.

---

## Disk Eligibility & Mounting Rules

A disk appears in the picker if:
- Its parent device reports USB transport in `lsblk`.
- Its partition `fstype` is in the explicit allowlist in `internal/config/types.go`: `exfat`, `ntfs`, `ext2`, `ext3`, `ext4`, `xfs`, `btrfs`, `hfsplus`, or `apfs`. `vfat`/FAT32 is intentionally excluded because its 4 GiB per-file limit can fail mid-backup for video libraries. Unsupported filesystem types are hidden from the picker.

Eligibility is only a candidate filter. Backup preflight re-checks the filesystem type, then requires the partition to mount read-write (`statfs` `ST_RDONLY` check plus a write-probe file before any backup writes). Thus HFS+/APFS partitions may be listed when detected, but read-only mounts—common for those filesystems on Linux—are rejected with a clear error and no partial backup. Unmounted partitions are mounted with `udisksctl`; partitions already mounted are used as-is and left mounted. Disks are never formatted.

Failure modes:
- If mount fails, present user with a clear error: "Unable to mount disk: <reason>".
- If the filesystem type is unsupported or the mount is read-only, fail preflight with an actionable message and record history; do not create backup directories.
- If insufficient space, abort with `Status = error` and record history.

---

## History Management

- File: location determined by `BackupHistoryFile` in `internal/config/paths_*.go`.
- Format: JSON object `{"backups": [ ... ]}` containing a `BackupHistoryEntry` array (pretty-printed).
- Retention: automatically prune to the last 100 entries on save.
- Permissions: history files are written with mode `0600`.
- Writes must be atomic:
  - Write to a temp file in the same directory, fsync, chmod `0600`, then `os.Rename` to final file.
  - `AddBackupEntry` holds a mutex across load-modify-save so concurrent entries cannot overwrite each other.
- Reads are tolerant: if the file is missing, return empty history. If it is corrupt JSON, rename it to `<file>.corrupt-<timestamp>` for evidence, log a warning, and start fresh; I/O errors still fail loudly.

---

## Error Handling & Reporting

- All errors should:
  - Update `BackupState.Status = "error"` and `ErrorMessage`.
  - Log with structured logging `slog.Error` including details and stack where useful.
  - Append a `BackupHistoryEntry` with `Status = failed` and `ErrorMessage`.
- For user-facing messages, prefer short, actionable text (e.g., "Mount failed: permission denied").
- Optional parity failures after a successful copy/verify are reported as success-with-warning: `BackupHistoryEntry.Status` remains `success`, `ParityStatus` is `failed`, and `ParityError` explains what happened. Missing `par2` is caught in preflight and fails the backup before writes with an actionable message. Selecting parity forces rsync `--checksum` verification even when the Verify checkbox is off.
- Stale root parity cleanup failure (for example a symlink or directory named `backup.par2`/`backup-parity.txt`) is a pre-write failure so old parity cannot be mistaken for protection of the new snapshot. PAR2 generation failures clean up staged/partially published artifacts and do not invalidate the primary backup.

---

## Testing & Troubleshooting

Testing recommendations:
- Unit-test parsing logic for rsync lines and mapping to progress.
- Unit-test mount-point/layout canonicalization and rejection of symlinked backup paths, forced checksum when parity is requested, 5% space reserve, parity manifest construction (library regular files + current config zip, symlink/special skipping, deterministic ordering), automatic numbered-set splitting and instructions, staged validation/publication/cleanup, refusal/removal of stale or non-regular canonical artifacts, complete-state parity-warning/success fragment rendering, generic history parity labels, and non-JS/full-page status responses. When `par2` is installed, the integration test generates root-level parity for nested library files plus the config zip, corrupts the files, runs `par2 repair backup.par2` from the backup root, and verifies original bytes are restored.
- Integration tests (manual or CI with loopback mounts) for:
  - Full backup with small sample library.
  - `--checksum` path for correctness and performance.
  - Parity requested/success/failure paths and history status.
  - Failure injection: simulate mount failure, rsync error, disk removal.

Troubleshooting quick checklist:
- Check service logs (binary) for structured messages.
- Verify `backup-history.json` for last recorded error details.
- Re-run the same command line used by the service manually (mount, rsync) to reproduce issues.

---

## Configuration & Where to Change Code

- Start point for handlers: `internal/handlers/backup.go`.
- Core orchestration and state: `internal/services/backup.go`.
- Preflight/layout/space checks: `internal/services/backup_preflight.go`.
- Optional par2 parity helpers: `internal/services/backup_parity.go`.
- Disk discovery/mount helpers: `internal/system/commands.go`.
- Templates for status fragments: `internal/templates/web/backup_status.html`, with disk options/fallbacks in `disk_options.html` and `no_disks.html`.
- History file path: `internal/config/paths_prod.go` and `paths_dev.go`.

When changing behavior:
- Update tests around rsync parsing.
- Keep UI fragment shape stable to avoid HTMX mismatches.
- Preserve atomic file operations and mutex protections.

---

## Security & Safety Notes

- The backup service performs privileged operations (mount, database dump). Code paths must validate inputs and sanitize disk identifiers.
- Runs as root in production; restrict web access with reverse proxy auth (Caddy) or network-level controls (Tailscale).
- Consider adding a dry-run or simulation mode for safer testing on production hosts.

---

## Quick Operator Commands (examples)

- Manually run a config-only backup flow (for debugging):
  - Mount disk, create folders, tar/zip the config files, unmount — mimic what service does.
- Test rsync parsing with a small copy and `--info=progress2` to inspect stdout formatting.

---

## Checklist Before Merging Changes

- [ ] New code includes unit tests for parsing & mapping.
- [ ] Backup concurrency protections remain intact.
- [ ] Atomic writes for history and temp files preserved.
- [ ] UI fragments updated alongside handler changes.
- [ ] Operation tested in `-tags dev` mode using `test/` directories.

---

This file is a living reference for the backup subsystem. For operational runbooks, refer to `docs/setup/storage.md` and `docs/claude/architecture.md` for broader context.