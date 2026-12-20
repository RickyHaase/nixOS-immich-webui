# Backup System Implementation

This document describes the design constraints, current implementation, and future plans for the backup system.

## Design Constraints

1. **No Disk Formatting**: We will NOT format any disks. No data will ever be destroyed or overwritten except for that data which is in `[external drive]/immich-server-backup`.

2. **Supported Writable Filesystems**: USB backup partitions must use a filesystem on an explicit allowlist of common Linux-usable types: exFAT, NTFS, ext2/3/4, XFS, Btrfs, HFS+, and APFS. Discovery uses the on-disk `fstype` reported by `lsblk`; backup preflight then requires the partition to mount and pass a read-only/writability check before any files are written. Unsupported filesystems and read-only mounts (common for APFS/HFS+ on Linux) are rejected with an actionable error and no partial backup. No disk is ever formatted.
   - exFAT remains the recommended cross-platform choice for USB backup disks.
   - NTFS works read-write when Linux has the `ntfs3` kernel driver or `ntfs-3g` available.
   - ext2/3/4, XFS, and Btrfs work when the matching Linux kernel support is available, but are not natively readable on Windows/macOS.
   - HFS+ and APFS depend on Linux driver/tooling availability; journaled HFS+ and typical APFS volumes mount read-only or fail to mount on Linux and are rejected at preflight unless a writable driver is present.
   - vfat/FAT32 is intentionally excluded because its 4 GiB per-file limit can fail mid-backup for video libraries; use exFAT or NTFS instead.
   - ZFS is not supported as a USB backup target. Anyone who wants a ZFS-based backup can configure syncoid in `admin.nix`.

3. **Shared Usage**: Users are welcome to use the backup HDD for other things so long as `/immich-server-backup` is expected to be overwritten during system backups.

## Current State of Backups
- The webUI displays USB partitions with a supported filesystem as "eligible disks" and shows each partition's filesystem type in the picker. Unsupported filesystems are hidden; read-only mounts fail preflight with an actionable error.
- The backup writes only under `<mountpoint>/immich-server-backup/`:
  - `library/` is a flat rsync mirror of `/tank/immich/library` (`--delete` is confined to this folder).
  - `config/config-YYYYMMDD-HHMMSS.zip` contains the essential config files, the latest existing Immich DB dump from `/tank/immich/backups`, supplemental compose/env/nix files, and a restore readme.
- Before writing, the mount point is canonicalized with `filepath.EvalSymlinks` and existing symlinks or non-directories at `immich-server-backup`, `library`, or `config` are rejected. Managed root parity files from previous runs are removed before writes; inability to inspect/remove them (including symlinks/non-regular files) aborts before writing, and parity generation refuses existing canonical `.par2` artifacts and checks generated files are regular.
- Optional parity data (default off): checking "Include parity data (5% PAR2) for the backed-up library and config/database archive" generates PAR2 recovery set(s) for the current snapshot: every regular file under `<BackupRoot>/library/` plus this run's `config/config-YYYYMMDD-HHMMSS.zip`.
  - Selecting parity automatically forces rsync checksum verification (`--checksum`) even when the Verify checkbox is unchecked, and parity runs only after rsync succeeds.
  - Scope excludes historical config zips, adds no extra tarball, and skips symlinks/special files (deterministic sorted manifest via `Lstat`/`WalkDir`, passed as `@manifest`); no config-only `.par2` files are generated.
  - Redundancy is fixed at 5% (`par2 create -q -r5 @manifest`, no `-n1`) from the backup root. Normal output is `backup.par2` plus `backup.vol*.par2` at the root, next to `library/` and `config/`. If the snapshot exceeds the safe set size (20,000 regular files, kept below par2cmdline's 32,768 source-block limit), regular files are automatically split into numbered sets `backup-001.par2`, `backup-002.par2`, … (each at 5%); generated `backup-parity.txt` lists every index with verify/repair commands. Total overhead remains approximately 5%.
  - Preflight verifies `par2` (par2cmdline) is available when parity is requested and reserves 5% of the library + config/database payload size for parity output.
  - Outputs are staged under temporary names at the backup root and validated (regular index plus at least one regular recovery volume per set) before publishing volumes, indexes, and instructions; partial staged/published artifacts are cleaned up on failure.
  - Failure policy: if copy/verify succeeds but parity generation fails, the backup is recorded as `success` with `parityStatus: "failed"` and `parityError`; UI shows "success with parity warning" because the primary backup files are intact. If the backup fails before the parity step, requested parity is recorded as `not_run`.
  - Recovery tool links: macOS ModernPAR (https://github.com/smandable/ModernPAR), Windows MultiPar (https://github.com/Yutaka-Sawada/MultiPar) or legacy QuickPar (http://quickpar.org.uk/), Linux par2cmdline (https://github.com/Parchive/par2cmdline). The same links are included in the config zip readme, `backup-parity.txt`, and restore doc.
- Before mounting or copying, preflight checks verify the selected disk's filesystem type and mount readability/writability, the source library, latest DB dump, required config files, destination writability, and free space (library size + DB dump/config payload + optional 5% parity reserve + 256 MiB margin). The estimate is conservative and reserves the full library size even for repeat backups. Failures stop before writes and are reported in the UI and history with the failing phase.
- Backup requests are single-flight in the service; a second request while one is active receives a conflict error. No-JS form submissions redirect to a full `/backupstatus` page that refreshes while active, while HTMX requests receive inline fragments.
- The disk is mounted only if needed and unmounted only when the backup mounted it; a disk that was already mounted is left mounted.
- Config staging uses an OS temp directory cleaned up on every exit path, and the zip is written to a temp file then renamed into place.
- Backup history is stored in a JSON file with atomic writes (`0600` permissions, serialized updates), capped at 100 entries; corrupt history files are preserved as `.corrupt-<timestamp>` and a fresh file is started.
- There is still no restore UI, scheduling, backup verification beyond rsync checksum progress, or historical log page.

## Backup UX

1. Connect USB disk (pre-formatted with a supported writable filesystem; exFAT recommended).
2. Select disk from dropdown in admin webUI.
3. Click Backup.
4. Progress bar or modal of some sort needs to start and the backup button is unclickable.

## Backup Backend
1. USB disks are read and eligible disks data is returned to the UX.
2. When a backup request is submitted, it contains the drive identifier to be used alongside the request.
  - Need to validate this before proceeding.
3. A process is spawned to start the new backup.
  - The program needs to keep track that 1) there is a backup in progress and 2) the progress of the backup to report back to the UI when it checks in.
4. The backup process does the following:
  - Runs preflight validation (disk filesystem type, read-only mount check, sources, latest DB dump, target writability, free space). Read-only or unsupported targets stop before any directories or files are created.
  - Copies the latest DB dump from `/tank/immich/backups` into the config zip (future improvement is to generate a new one at the time of backup request).
  - Copies all required config files and zips them with the DB dump into `config/config-YYYYMMDD-HHMMSS.zip` under `/usbdisk/immich-server-backup/`.
  - Performs an rsync of the Immich library folder into `/usbdisk/immich-server-backup/library`.
  - If parity was requested, forces checksum verification and after rsync succeeds generates 5% PAR2 recovery set(s) at the backup root for every regular file in `library/` plus this run's config zip (auto-splitting into numbered sets with `backup-parity.txt` instructions if the library is very large).
5. When done, records history and unmounts the disk if the backup mounted it.

## MISC notes during dev

### Future functionality considerations
1. Quick Backup - Just does an rsync that will run a diff based on metadata, deleting anything that’s been deleted from the source.
2. Verification - Verifies hashes of all files on both sides. Increases reads from both drives but does not increase writes.
3. Full - performs a full re-copy, increasing writes on target device. Runs hash verification afterwards.

Eventually will need to do some capacity checks:
1. Is the disk partition greater than or equal to the size of the library + 2GB (DB & config backups)?
2. Is the free space + existing Immich backups greater than the size of the library + DB dump?

At some point will need to start generating new pg-dumps but at this stage in development, we’re sticking with copying the one from the previous night.

SD Cards and internal disks might become an eligible backup medium in the future - for now, USB is the expected and only supported method.

### Backup History
Need to keep a log of backups.

Backup Log
[time] [status] [notes]

Will parse and generate an HTML page that will highlight success/fail in an easily glanceable UI… perhaps just include a small 1-week log next to the backup UI on the main page (think uptime kuma |||||||).

I'm thinking the UX could be just a link at the bottom of the manual backup section that links to another page "backup history and schedule" and on that page have the UI for selecting the options and enabling the backup cron as well as viewing the backup logs in a nicely formatted HTML table.

### scripts/commands tested before implementing in Go
#### Get disk Information

Need this function to get all eligible disks and return an array of disk objects.

Eligible disk:
- Transport == USB
- FSType is in the USB backup allowlist defined in `internal/config/types.go` (exfat, ntfs, ext2, ext3, ext4, xfs, btrfs, hfsplus, apfs)

Disk Object:
```
struct EligibleDisk {
    var label string
    var size string
    var model string
    var name string
    var filesystem string
}
```

Historical shell equivalent (the real allowlist lives in `internal/config/types.go`):
```
lsblk -J -o NAME,SIZE,FSTYPE,TRAN,MODEL,LABEL | jq -r '
  .blockdevices[] | select(.tran == "usb") as $disk |
  $disk.children[]? | select(.fstype | IN("exfat","ntfs","ext2","ext3","ext4","xfs","btrfs","hfsplus","apfs")) |
  "\(.label // "No Label")" | \(.size) | \($disk.model) | \(.name) | \(.fstype)'
```

#### Config files and DB backup
copies the latest Immich DB dump
```
(cd /tank/immich/backups && cp "$(ls -t /tank/immich/backups/ | head -n 1)" ~/tempconfig/"$(ls -t /tank/immich/backups/ | head -n 1)")

/run/media/root/Backup Disk
```
copy the current immich-config.json
```
cp /tank/immich/immich-config.json ~/tempconfig/immich-config.json
```
copy nixos config folder
```
cp -r /etc/nixos ~/tempconfig/nixos
```
copy immich compose
```
cp -r ~/immich-app ~/tempconfig/immich-app
```
add readme
```
echo "For restore instructions, go to https://github.com/rickyhaase/nixos-immich-webui/docs/restore-from-backup" > ~/tempconfig/readme.txt
```
zip and add to usb disk
```
mkdir /run/media/root/Backup\ Disk/immich-server-backup/config
zip -r "/run/media/root/Backup Disk/immich-server-backup/config/config-$(date +\%Y\%m\%d-\%H\%M\%S).zip" ~/tempconfig
```
remove temp files
```
rm -rf ~/tempconfig/*
```

NOTE: the implemented backup names zips with a timestamp (`config-YYYYMMDD-HHMMSS.zip`) so repeated runs do not overwrite an earlier archive.

#### library backup
```
rsync -a --info=progress2 --delete /tank/immich/library/ /run/media/root/Backup\ Disk/immich-server-backup/library/
```
NOTE: need to figure out how to pass progress to webUI

#### Backup POST

- Receive post request with device name
- Run Get Disk Information
- Compare received device name against eligible disks
    - If no match, exit returning error for invalid request - disk DNE or is ineligible. Please use a USB partition with a supported writable filesystem (exFAT recommended).
- mount the disk
- get the mount point
- check if [mountpoint]/immich-server-backup exists
- create it if not
- rsync Immich library to [mountpoint]/immich-server-backup/
- Unmount disk
- inform user disk can be disconnected

NOTE: This flow changes a decent bit during implementation

#### Backup Progress
This is going to be an interesting problem to solve that I currently haven’t the least idea of how to do it but I’m sure HTMX has some trick up their sleeve.

#### Scheduled Backups
Cron job that calls binary with flags —backup —[dev]
Or do I want separate backup scripts that can be set up specifically for the cron job so that it works even without the Go binary being on the machine??
