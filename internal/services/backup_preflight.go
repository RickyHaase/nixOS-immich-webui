package services

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
)

const (
	// BackupRootName is the only directory the backup writes to on the USB disk.
	BackupRootName = "immich-server-backup"

	libraryDirName   = "library"
	configDirName    = "config"
	configTempPrefix = "nixmich-backup-"
	configZipLayout  = "20060102-150405"

	// Reserve room for staging files, zip metadata, and temporary write overhead.
	backupSpaceMarginBytes int64 = 256 * 1024 * 1024

	// statfsReadOnlyFlag is ST_RDONLY from Linux statfs(2) flags.
	statfsReadOnlyFlag = 0x1
)

// backupPaths holds the host-side source locations used by a backup run.
// Keeping them in one value makes preflight checks and tests straightforward.
type backupPaths struct {
	libraryDir   string
	dbBackupsDir string
	nixDir       string
	nixConfig    string
	immichConfig string
	composeFile  string
	envFile      string
}

func defaultBackupPaths() backupPaths {
	return backupPaths{
		libraryDir:   filepath.Join(config.TankImmich, "library"),
		dbBackupsDir: filepath.Join(config.TankImmich, "backups"),
		nixDir:       config.NixDir,
		nixConfig:    filepath.Join(config.NixDir, config.NixConfigFile),
		immichConfig: filepath.Join(config.TankImmich, config.ImmichConfigFile),
		composeFile:  filepath.Join(config.ImmichDir, "docker-compose.yml"),
		envFile:      filepath.Join(config.ImmichDir, ".env"),
	}
}

type configSourceFile struct {
	label string
	path  string
}

func (p backupPaths) requiredConfigFiles() []configSourceFile {
	return []configSourceFile{
		{label: config.NixConfigFile, path: p.nixConfig},
		{label: config.ImmichConfigFile, path: p.immichConfig},
		{label: "docker-compose.yml", path: p.composeFile},
		{label: ".env", path: p.envFile},
	}
}

// backupLayout describes where files may be written for a mounted backup disk.
type backupLayout struct {
	mountPoint string
	root       string
	libraryDir string
	configDir  string
}

func resolveBackupLayout(mountPoint string) (backupLayout, error) {
	cleaned, err := validateMountPoint(mountPoint)
	if err != nil {
		return backupLayout{}, err
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return backupLayout{}, fmt.Errorf("cannot resolve mount point %s: %w", cleaned, err)
	}
	resolved, err = validateMountPoint(resolved)
	if err != nil {
		return backupLayout{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return backupLayout{}, fmt.Errorf("cannot access mount point %s: %w", resolved, err)
	}
	if !info.IsDir() {
		return backupLayout{}, fmt.Errorf("mount point is not a directory: %s", resolved)
	}

	layout := backupLayout{
		mountPoint: resolved,
		root:       filepath.Join(resolved, BackupRootName),
	}
	layout.libraryDir = filepath.Join(layout.root, libraryDirName)
	layout.configDir = filepath.Join(layout.root, configDirName)

	for _, target := range []string{layout.root, layout.libraryDir, layout.configDir} {
		if !pathWithin(resolved, target) {
			return backupLayout{}, fmt.Errorf("backup path %s escapes mount point %s", target, resolved)
		}
		if err := checkExistingBackupDir(target); err != nil {
			return backupLayout{}, err
		}
	}
	return layout, nil
}

// checkExistingBackupDir rejects existing symlinks and non-directories at a
// path inside the backup root. Missing paths are allowed and created later.
func checkExistingBackupDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect backup path %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to use symlinked backup path %s", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("backup path is not a directory: %s", path)
	}
	return nil
}

// ensureBackupDirectory creates path if missing and rejects symlinks or
// non-directories. Its parent must already be a validated real directory.
func ensureBackupDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(path, 0755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("create backup directory %s: %w", path, mkErr)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("cannot inspect backup directory %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to use symlinked backup directory %s", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("backup path is not a directory: %s", path)
	}
	return nil
}

func validateMountPoint(mountPoint string) (string, error) {
	trimmed := strings.TrimSpace(mountPoint)
	if trimmed == "" {
		return "", fmt.Errorf("mount point is empty")
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("mount point is not an absolute path: %q", trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == string(filepath.Separator) {
		return "", fmt.Errorf("refusing to use filesystem root as backup mount point")
	}
	return cleaned, nil
}

func validateDiskIdentifier(disk string) error {
	if disk == "" {
		return fmt.Errorf("disk identifier is empty")
	}
	if strings.TrimSpace(disk) != disk {
		return fmt.Errorf("disk identifier contains leading or trailing whitespace: %q", disk)
	}
	if disk == "." || disk == ".." || strings.ContainsAny(disk, `/\`) {
		return fmt.Errorf("invalid disk identifier: %q", disk)
	}
	return nil
}

// validateBackupFilesystem re-checks the partition filesystem type before
// mounting. Discovery uses the same allowlist; this protects direct callers and
// selections that became stale.
func validateBackupFilesystem(filesystem string) error {
	cleaned := strings.ToLower(strings.TrimSpace(filesystem))
	if cleaned == "" {
		return fmt.Errorf("no filesystem detected; supported filesystems for USB backups: %s", config.SupportedBackupFilesystemsLabel())
	}
	if !config.IsSupportedBackupFilesystem(cleaned) {
		return fmt.Errorf("filesystem %q is not supported for USB backups; supported filesystems: %s", strings.TrimSpace(filesystem), config.SupportedBackupFilesystemsLabel())
	}
	return nil
}

// checkMountWritable rejects read-only mounts before the backup creates any
// directories or files. The write probe in checkWritableDir remains the final
// guard for permission or driver-level write failures.
func checkMountWritable(mountPoint, filesystem string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(mountPoint, &stat); err != nil {
		return fmt.Errorf("cannot inspect backup filesystem at %s: %w", mountPoint, err)
	}
	if stat.Flags&statfsReadOnlyFlag != 0 {
		return readOnlyFilesystemError(mountPoint, filesystem)
	}
	return nil
}

func readOnlyFilesystemError(mountPoint, filesystem string) error {
	label := strings.TrimSpace(filesystem)
	if label == "" {
		label = "unknown"
	}
	return fmt.Errorf(
		"backup target %s (filesystem %s) is mounted read-only; refusing to write a partial backup. Remount it read-write or use a writable filesystem such as exFAT or NTFS",
		mountPoint, label,
	)
}

// pathWithin reports whether target is lexically strictly inside base.
// Callers must also resolve the mount point and reject symlinked directories.
func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != "." &&
		rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

// preflightSources verifies host-side inputs and returns the selected database dump.
func preflightSources(paths backupPaths) (string, error) {
	libraryInfo, err := os.Stat(paths.libraryDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("library source directory not found: %s", paths.libraryDir)
		}
		return "", fmt.Errorf("cannot access library source directory %s: %w", paths.libraryDir, err)
	}
	if !libraryInfo.IsDir() {
		return "", fmt.Errorf("library source path is not a directory: %s", paths.libraryDir)
	}

	for _, source := range paths.requiredConfigFiles() {
		info, err := os.Stat(source.path)
		if err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("required config source %s not found: %s", source.label, source.path)
			}
			return "", fmt.Errorf("cannot access required config source %s at %s: %w", source.label, source.path, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("required config source %s is a directory, expected a file: %s", source.label, source.path)
		}
	}

	return findLatestDBDump(paths.dbBackupsDir)
}

// findLatestDBDump picks the newest regular file in the Immich backup directory.
// Ties are broken by filename so repeated runs choose the same dump.
func findLatestDBDump(backupsDir string) (string, error) {
	info, err := os.Stat(backupsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("database backup directory not found: %s", backupsDir)
		}
		return "", fmt.Errorf("cannot access database backup directory %s: %w", backupsDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("database backup path is not a directory: %s", backupsDir)
	}

	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		return "", fmt.Errorf("cannot read database backup directory %s: %w", backupsDir, err)
	}

	type candidate struct {
		name    string
		modTime time.Time
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		entryInfo, err := entry.Info()
		if err != nil {
			return "", fmt.Errorf("cannot inspect database backup %s: %w", filepath.Join(backupsDir, entry.Name()), err)
		}
		if !entryInfo.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, candidate{name: entry.Name(), modTime: entryInfo.ModTime()})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no database dump files found in %s", backupsDir)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].name > candidates[j].name
		}
		return candidates[i].modTime.After(candidates[j].modTime)
	})
	return filepath.Join(backupsDir, candidates[0].name), nil
}

// estimateBackupSpace compares the expected backup size against free bytes on targetPath.
// When includeParity is true, it reserves roughly 10% of the database dump size
// for parity files protecting the config/database archive.
func estimateBackupSpace(srcLibrary, dbDumpPath, targetPath string, includeParity bool) (required, available int64, err error) {
	libraryBytes, err := directorySize(srcLibrary)
	if err != nil {
		return 0, 0, err
	}

	dumpInfo, err := os.Stat(dbDumpPath)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot stat database dump %s: %w", dbDumpPath, err)
	}
	if !dumpInfo.Mode().IsRegular() {
		return 0, 0, fmt.Errorf("database dump is not a regular file: %s", dbDumpPath)
	}

	var parityReserve int64
	if includeParity {
		parityReserve = (dumpInfo.Size()*parityRedundancyPercent + 99) / 100
	}
	required = libraryBytes + dumpInfo.Size() + parityReserve + backupSpaceMarginBytes
	available, err = availableBytes(targetPath)
	if err != nil {
		return 0, 0, err
	}

	if available < required {
		details := fmt.Sprintf("%s library + %s database dump", formatBytes(libraryBytes), formatBytes(dumpInfo.Size()))
		if parityReserve > 0 {
			details += fmt.Sprintf(" + %s parity reserve", formatBytes(parityReserve))
		}
		details += fmt.Sprintf(" + %s margin", formatBytes(backupSpaceMarginBytes))
		return required, available, fmt.Errorf(
			"insufficient free space on backup target %s: required %s (%s), available %s",
			targetPath,
			formatBytes(required),
			details,
			formatBytes(available),
		)
	}
	return required, available, nil
}

func directorySize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk %s: %w", path, walkErr)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func availableBytes(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("cannot determine free space for %s: %w", path, err)
	}
	if stat.Bsize <= 0 {
		return 0, fmt.Errorf("invalid filesystem block size for %s", path)
	}

	bytes := uint64(stat.Bavail) * uint64(stat.Bsize)
	if bytes > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(bytes), nil
}

func checkWritableDir(dir string) error {
	probe, err := os.CreateTemp(dir, ".nixmich-write-check-*")
	if err != nil {
		return fmt.Errorf("backup directory is not writable: %s: %w", dir, err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probePath)
		return fmt.Errorf("failed to close write probe in %s: %w", dir, err)
	}
	if err := os.Remove(probePath); err != nil {
		return fmt.Errorf("failed to remove write probe in %s: %w", dir, err)
	}
	return nil
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value := float64(bytes)
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= unit
		if value < unit || suffix == "TiB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%d B", bytes)
}
