package services

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
)

const maxBackupHistoryEntries = 100

// ErrBackupInProgress is returned when another backup already owns the service.
var ErrBackupInProgress = errors.New("a backup is already in progress")

// backupHistoryMu serializes read-modify-write updates to the history file.
var backupHistoryMu sync.Mutex

// BackupState tracks the current state of a backup operation
type BackupState struct {
	InProgress      bool      `json:"inProgress"`
	Status          string    `json:"status"` // "idle", "starting", "preflight", "mounting", "configs", "library", "parity", "unmounting", "complete", "error"
	CurrentStep     string    `json:"currentStep"`
	ProgressPercent int       `json:"progressPercent"`
	TotalFiles      int64     `json:"totalFiles"`
	ProcessedFiles  int64     `json:"processedFiles"`
	CurrentFile     string    `json:"currentFile"`
	StartTime       time.Time `json:"startTime"`
	ErrorMessage    string    `json:"errorMessage"`
	VerifyChecksum  bool      `json:"verifyChecksum"`
	ParityRequested bool      `json:"parityRequested"`
	ParityStatus    string    `json:"parityStatus"` // "not_requested", "not_run", "success", "failed"
	ParityError     string    `json:"parityError"`
}

// BackupHistoryEntry represents a single backup operation record
type BackupHistoryEntry struct {
	Timestamp        time.Time `json:"timestamp"`
	Status           string    `json:"status"` // "success", "failed"
	DurationSec      int       `json:"durationSec"`
	FilesBackedUp    int64     `json:"filesBackedUp"`
	TotalSizeMB      int64     `json:"totalSizeMB"`
	DiskUsed         string    `json:"diskUsed"`
	BackupType       string    `json:"backupType"` // "usb" (future: "internal", "safety")
	ErrorMessage     string    `json:"errorMessage"`
	VerifiedChecksum bool      `json:"verifiedChecksum"`
	ParityRequested  bool      `json:"parityRequested"`
	ParityStatus     string    `json:"parityStatus"` // "not_requested", "not_run", "success", "failed"
	ParityError      string    `json:"parityError,omitempty"`
}

// BackupHistory maintains a log of backup operations
type BackupHistory struct {
	Backups []BackupHistoryEntry `json:"backups"`
}

// BackupService handles backup operations
type BackupService struct {
	state   BackupState
	stateMu sync.RWMutex
}

// NewBackupService creates a new backup service
func NewBackupService() *BackupService {
	return &BackupService{
		state: BackupState{
			Status: "idle",
		},
	}
}

// GetState returns a copy of the current backup state (thread-safe)
func (s *BackupService) GetState() BackupState {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.state
}

// setState updates the backup state (thread-safe)
func (s *BackupService) setState(status string, progressPercent int, currentStep string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.Status = status
	s.state.ProgressPercent = progressPercent
	s.state.CurrentStep = currentStep
	slog.Debug("Backup state updated", "status", status, "progress", progressPercent, "step", currentStep)
}

// setError sets an error state (thread-safe)
func (s *BackupService) setError(errorMsg string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.Status = "error"
	s.state.InProgress = false
	s.state.ErrorMessage = errorMsg
	slog.Error("Backup error", "error", errorMsg)
}

// setComplete marks the backup complete and releases the in-progress slot while
// preserving parity result fields for the completion status fragment.
func (s *BackupService) setComplete(progressPercent int, currentStep string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.Status = "complete"
	s.state.InProgress = false
	s.state.ProgressPercent = progressPercent
	s.state.CurrentStep = currentStep
	slog.Debug("Backup state updated", "status", "complete", "progress", progressPercent, "step", currentStep)
}

// resetStateIfComplete resets the state to idle only if no newer backup started.
func (s *BackupService) resetStateIfComplete(startTime time.Time) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.state.Status == "complete" && s.state.StartTime.Equal(startTime) {
		s.state = BackupState{
			Status: "idle",
		}
	}
}

// setParityResult records the completion state of the optional parity step (thread-safe)
func (s *BackupService) setParityResult(status, errorMsg string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.ParityStatus = status
	s.state.ParityError = errorMsg
}

type backupRun struct {
	startTime      time.Time
	verifyChecksum bool
	includeParity  bool
	parityStatus   string
}

// beginBackup atomically claims the single backup slot and initializes state.
// Parity protection is only meaningful after checksum verification, so
// requesting parity always enables rsync --checksum even if Verify was off.
func (s *BackupService) beginBackup(verifyChecksum, includeParity bool) (backupRun, error) {
	if includeParity {
		verifyChecksum = true
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.state.InProgress {
		return backupRun{}, ErrBackupInProgress
	}

	parityStatus := parityStatusNotRequested
	if includeParity {
		parityStatus = parityStatusNotRun
	}
	startTime := time.Now()
	s.state = BackupState{
		InProgress:      true,
		Status:          "starting",
		CurrentStep:     "Initializing backup",
		ProgressPercent: 0,
		StartTime:       startTime,
		VerifyChecksum:  verifyChecksum,
		ParityRequested: includeParity,
		ParityStatus:    parityStatus,
	}
	return backupRun{
		startTime:      startTime,
		verifyChecksum: verifyChecksum,
		includeParity:  includeParity,
		parityStatus:   parityStatus,
	}, nil
}

// StartBackup atomically claims the single backup slot and runs the backup in
// the background. It returns ErrBackupInProgress if a backup is already active.
func (s *BackupService) StartBackup(disk string, verifyChecksum bool, includeParity bool) error {
	run, err := s.beginBackup(verifyChecksum, includeParity)
	if err != nil {
		return err
	}

	go func() {
		slog.Info("Starting backup in background", "disk", disk, "verify", run.verifyChecksum, "parity", run.includeParity)
		if _, err := s.runBackup(disk, run); err != nil {
			slog.Error("| Backup failed |", "err", err)
		} else {
			slog.Info("| Backup completed successfully |")
		}
	}()
	return nil
}

// BackupToUSB performs a complete backup to the specified USB disk synchronously.
func (s *BackupService) BackupToUSB(disk string, verifyChecksum bool, includeParity bool) (string, error) {
	run, err := s.beginBackup(verifyChecksum, includeParity)
	if err != nil {
		return "", err
	}
	return s.runBackup(disk, run)
}

func (s *BackupService) runBackup(disk string, run backupRun) (string, error) {
	verifyChecksum := run.verifyChecksum
	includeParity := run.includeParity
	slog.Debug("backupToUSB() - Start", "disk", disk, "verify", verifyChecksum, "parity", includeParity)

	startTime := run.startTime
	parityStatus := run.parityStatus
	parityError := ""

	paths := defaultBackupPaths()
	var (
		mountedByUs      bool
		unmountAttempted bool
	)

	cleanupMounted := func() {
		if !mountedByUs || unmountAttempted {
			return
		}
		unmountAttempted = true
		if err := s.unmountDisk(disk); err != nil {
			slog.Warn("Failed to unmount disk after backup failure", "disk", disk, "err", err)
		}
	}
	// Best-effort cleanup on failure. Never unmount a disk we did not mount.
	defer cleanupMounted()

	// Helper function to handle errors and update history once per failure.
	handleError := func(err error, step string) (string, error) {
		// Finish cleanup and history before releasing the in-progress slot so
		// another backup cannot start while this run still owns the disk.
		cleanupMounted()
		message := fmt.Sprintf("%s failed: %v", step, err)
		if historyErr := AddBackupEntry(BackupHistoryEntry{
			Timestamp:        time.Now(),
			Status:           "failed",
			DurationSec:      int(time.Since(startTime).Seconds()),
			DiskUsed:         disk,
			BackupType:       "usb",
			ErrorMessage:     message,
			VerifiedChecksum: verifyChecksum,
			ParityRequested:  includeParity,
			ParityStatus:     parityStatus,
			ParityError:      parityError,
		}); historyErr != nil {
			slog.Error("Failed to record failed backup in history", "err", historyErr)
		}
		s.setError(message)
		return "", fmt.Errorf("%s: %w", step, err)
	}

	if err := validateDiskIdentifier(disk); err != nil {
		return handleError(err, "Preflight check")
	}

	// ============== Preflight (selected disk filesystem) ==============
	s.setState("preflight", 0, "Checking backup prerequisites")
	filesystem, err := getDiskFilesystem(disk)
	if err != nil {
		return handleError(err, "Preflight check")
	}
	if err := validateBackupFilesystem(filesystem); err != nil {
		return handleError(fmt.Errorf("disk %s: %w", disk, err), "Preflight check")
	}

	// ============== Preflight (host sources) ==============
	dbDumpPath, err := preflightSources(paths)
	if err != nil {
		return handleError(err, "Preflight check")
	}
	if includeParity {
		if err := checkParityTool(); err != nil {
			return handleError(err, "Preflight check")
		}
	}

	// ============== Mount Disk ==============
	s.setState("mounting", 0, "Checking backup disk")
	mountPoint, err := getDiskMountPoint(disk)
	if err != nil {
		return handleError(err, "Mount check")
	}

	if mountPoint == "" {
		slog.Debug("Disk is not mounted, attempting to mount", "disk", disk)
		s.setState("mounting", 0, "Mounting backup disk")
		if err := mountDisk(disk); err != nil {
			return handleError(err, "Mount")
		}
		mountedByUs = true

		mountPoint, err = getDiskMountPoint(disk)
		if err != nil {
			return handleError(err, "Mount re-check")
		}
	}
	if mountPoint == "" {
		return handleError(fmt.Errorf("disk %s has no mount point after mount attempt", disk), "Mount")
	}

	layout, err := resolveBackupLayout(mountPoint)
	if err != nil {
		return handleError(err, "Mount point validation")
	}

	if err := checkMountWritable(layout.mountPoint, filesystem); err != nil {
		return handleError(err, "Preflight check")
	}

	slog.Info("Ensuring backup directory exists...", "backupRoot", layout.root)
	if err := ensureBackupDirectory(layout.root); err != nil {
		return handleError(err, "Create backup directory")
	}

	if err := checkWritableDir(layout.root); err != nil {
		return handleError(err, "Preflight check")
	}
	required, available, err := estimateBackupSpace(paths, dbDumpPath, layout.root, includeParity)
	if err != nil {
		return handleError(err, "Preflight check")
	}
	slog.Info("Backup preflight passed", "requiredBytes", required, "availableBytes", available, "parity", includeParity)

	// Any previous parity set describes the old snapshot and becomes stale as
	// soon as this run starts writing. Remove managed parity files first so a
	// failed or parity-disabled run cannot leave misleading recovery data;
	// failure to remove them aborts before writes.
	if err := clearParityArtifacts(layout.root); err != nil {
		return handleError(err, "Parity cleanup")
	}

	// =============== Config Backups (0-10%) ===================
	s.setState("configs", 5, "Backing up configuration files and database")
	configZipPath, err := s.backupConfigs(layout, paths, dbDumpPath)
	if err != nil {
		return handleError(err, "Config backup")
	}

	// ===================Library Backup with Rsync (10-95%)==========================
	stepMsg := "Backing up photo library"
	if verifyChecksum {
		stepMsg = "Backing up photo library (with checksum verification)"
	}
	s.setState("library", 10, stepMsg)
	if err := s.backupLibrary(layout, paths, verifyChecksum); err != nil {
		return handleError(err, "Library backup")
	}

	filesBackedUp := s.GetState().ProcessedFiles

	// ============== Optional Parity (after copy/verify, before unmount) ==============
	if includeParity {
		s.setState("parity", 95, parityStepMessage(1, 1))
		progress := func(current, total int) {
			progressPercent := 95
			if total > 1 {
				progressPercent += (current - 1) * 3 / total
			}
			s.setState("parity", progressPercent, parityStepMessage(current, total))
		}
		if err := generateBackupParity(layout, configZipPath, progress); err != nil {
			// The primary backup is intact; report success with a parity warning.
			parityStatus = parityStatusFailed
			parityError = err.Error()
			s.setParityResult(parityStatus, parityError)
			slog.Warn("Parity generation failed; backup files are intact", "disk", disk, "err", err)
		} else {
			parityStatus = parityStatusSuccess
			parityError = ""
			s.setParityResult(parityStatus, "")
		}
	}

	// ================= Backups done - unmount only if we mounted =============
	if mountedByUs {
		unmountProgress := 95
		if includeParity {
			unmountProgress = 98
		}
		s.setState("unmounting", unmountProgress, "Unmounting backup disk")
		unmountAttempted = true
		if err := s.unmountDisk(disk); err != nil {
			return handleError(err, "Disk unmount")
		}
	}

	// ============== Complete ==============
	duration := int(time.Since(startTime).Seconds())
	completeStep := "Backup completed successfully"
	if parityStatus == parityStatusFailed {
		completeStep = "Backup completed (parity generation failed; backup files intact)"
	}
	// Add successful entry to history before publishing completion so another
	// backup cannot start while this run is still recording its result.
	if err := AddBackupEntry(BackupHistoryEntry{
		Timestamp:        time.Now(),
		Status:           "success",
		DurationSec:      duration,
		FilesBackedUp:    filesBackedUp,
		DiskUsed:         disk,
		BackupType:       "usb",
		VerifiedChecksum: verifyChecksum,
		ParityRequested:  includeParity,
		ParityStatus:     parityStatus,
		ParityError:      parityError,
	}); err != nil {
		slog.Error("Failed to record successful backup in history", "err", err)
	}
	s.setComplete(100, completeStep)

	// Reset state after a brief moment
	time.Sleep(2 * time.Second)
	s.resetStateIfComplete(startTime)

	slog.Debug("backupToUSB() - End")
	return "backup complete", nil
}

// backupConfigs backs up configuration files and database dumps and returns the zip path.
func (s *BackupService) backupConfigs(layout backupLayout, paths backupPaths, dbDumpPath string) (string, error) {
	tempDir, err := os.MkdirTemp("", configTempPrefix)
	if err != nil {
		return "", fmt.Errorf("create config staging directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			slog.Warn("Failed to remove config staging directory", "path", tempDir, "err", err)
		}
	}()
	slog.Debug("Created temporary directory for backup files", "tempDir", tempDir)

	// Create organized folder structure
	essentialDir := filepath.Join(tempDir, "essential")
	supplementalDir := filepath.Join(tempDir, "supplemental")
	nixFilesDir := filepath.Join(supplementalDir, "nix-files")

	for _, dir := range []string{essentialDir, supplementalDir, nixFilesDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("create staging directory %s: %w", dir, err)
		}
	}

	// ============= ESSENTIAL FILES (minimum for restore) =============
	slog.Debug("Backing up essential files")
	if err := config.CopyFile(paths.nixConfig, filepath.Join(essentialDir, "nixconfig.json")); err != nil {
		return "", fmt.Errorf("copy nixconfig.json: %w", err)
	}
	if err := config.CopyFile(dbDumpPath, filepath.Join(essentialDir, filepath.Base(dbDumpPath))); err != nil {
		return "", fmt.Errorf("copy database dump %s: %w", dbDumpPath, err)
	}
	if err := config.CopyFile(paths.immichConfig, filepath.Join(essentialDir, "immich-config.json")); err != nil {
		return "", fmt.Errorf("copy immich-config.json: %w", err)
	}

	// ============= SUPPLEMENTAL FILES (makes restore easier - no rebuild needed) =============
	slog.Debug("Backing up supplemental files")

	// Copy all .nix files (allows direct restore without rebuilding modules).
	// nixconfig.json is sufficient, so missing or unreadable .nix files are not fatal.
	nixFiles, err := filepath.Glob(filepath.Join(paths.nixDir, "*.nix"))
	if err != nil {
		return "", fmt.Errorf("list nix files in %s: %w", paths.nixDir, err)
	}
	if len(nixFiles) == 0 {
		slog.Warn("No .nix files found for supplemental backup", "dir", paths.nixDir)
	}
	for _, nixFile := range nixFiles {
		dst := filepath.Join(nixFilesDir, filepath.Base(nixFile))
		if err := config.CopyFile(nixFile, dst); err != nil {
			slog.Warn("Skipping optional nix file after copy error", "path", nixFile, "err", err)
		}
	}

	if err := config.CopyFile(paths.composeFile, filepath.Join(supplementalDir, "docker-compose.yml")); err != nil {
		return "", fmt.Errorf("copy docker-compose.yml: %w", err)
	}
	if err := config.CopyFile(paths.envFile, filepath.Join(supplementalDir, ".env")); err != nil {
		return "", fmt.Errorf("copy .env: %w", err)
	}

	// ============= README =============
	slog.Debug("Adding readme file")
	readmeContent := `Immich Server Backup - Restore Instructions

This backup contains everything needed to restore your Immich server.

FOLDER STRUCTURE:
  essential/
    - immich-config.json   : Immich application settings
    - nixconfig.json       : NixOS configuration (required)
    - *.sql.gz             : Database dump (required)

  supplemental/
    - nix-files/*.nix      : NixOS module files (optional - can be regenerated)
    - docker-compose.yml   : Immich container config
    - .env                 : Immich environment variables

RESTORE PRIORITY:
  1. ESSENTIAL files are the minimum needed to restore your server
  2. SUPPLEMENTAL files make restoration faster (no need to rebuild)

PARITY RECOVERY (OPTIONAL):
  If 5% parity was requested for this backup, .par2 files are stored at
  the backup root, next to library/ and config/:
    - backup.par2 plus backup.vol*.par2 for a normal backup, or
    - backup-001.par2, backup-002.par2, ... (and matching .vol*.par2 files)
      when a very large library requires multiple parity sets. The generated
      backup-parity.txt file in the backup root lists every exact index.
  Parity covers every regular file in the mirrored library/ folder and this
  config/database zip. Keep all .par2 files in the backup root and run the
  PAR2 client from the backup root (or set its basepath there), for example:
    cd /path/to/immich-server-backup
    par2 verify backup.par2
    par2 repair backup.par2
  For numbered sets, verify/repair each backup-NNN.par2 index file. Repair
  can require free space; copy the backup folder to writable storage first
  if needed. Parity is an extra recovery aid, not a replacement for backups.

  PAR2 repair tools:
    - macOS: ModernPAR - https://github.com/smandable/ModernPAR
    - Windows: MultiPar - https://github.com/Yutaka-Sawada/MultiPar
               QuickPar - http://quickpar.org.uk/
    - Linux: par2cmdline - https://github.com/Parchive/par2cmdline

For detailed restore instructions, visit:
https://github.com/RickyHaase/nixOS-immich-webui/blob/main/docs/admin/restore-from-backups.md

Generated: ` + time.Now().Format("2006-01-02 15:04:05")

	if err := os.WriteFile(filepath.Join(tempDir, "readme.txt"), []byte(readmeContent), 0644); err != nil {
		return "", fmt.Errorf("write readme file: %w", err)
	}

	// ============= ZIP AND SAVE =============
	slog.Debug("Creating backup directory on USB disk", "configBackupDir", layout.configDir)
	if !pathWithin(layout.root, layout.configDir) {
		return "", fmt.Errorf("refusing to write config backup outside backup root: %s", layout.configDir)
	}
	if err := ensureBackupDirectory(layout.root); err != nil {
		return "", err
	}
	if err := ensureBackupDirectory(layout.configDir); err != nil {
		return "", err
	}

	zipName := fmt.Sprintf("config-%s.zip", time.Now().Format(configZipLayout))
	if err := writeZipAtomically(tempDir, layout.configDir, zipName); err != nil {
		return "", err
	}
	zipPath := filepath.Join(layout.configDir, zipName)
	slog.Info("Config backup completed successfully", "file", zipPath)
	return zipPath, nil
}

// writeZipAtomically writes a zip in the target directory and renames it into place
// so an interrupted run never leaves a partial config-<timestamp>.zip behind.
func writeZipAtomically(sourceDir, targetDir, fileName string) error {
	if err := ensureBackupDirectory(targetDir); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(targetDir, ".config-*.zip.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config zip in %s: %w", targetDir, err)
	}
	tmpPath := tmpFile.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := writeZipArchive(tmpFile, sourceDir); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("create config zip: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temporary config zip: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temporary config zip: %w", err)
	}
	if err := os.Chmod(tmpPath, 0644); err != nil {
		// exFAT/FAT mounts often cannot represent POSIX modes; that should not fail a backup.
		slog.Warn("Could not set config zip permissions", "path", tmpPath, "err", err)
	}

	finalPath := filepath.Join(targetDir, fileName)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("move config zip into place: %w", err)
	}
	removeTmp = false
	return nil
}

func writeZipArchive(w io.Writer, sourceDir string) error {
	sourceRoot := filepath.Clean(sourceDir)
	zipWriter := zip.NewWriter(w)

	err := filepath.WalkDir(sourceRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == sourceRoot {
			return nil
		}

		rel, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)

		if entry.IsDir() {
			header.Name += "/"
			header.Method = zip.Store
			_, err := zipWriter.CreateHeader(header)
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		header.Method = zip.Deflate
		entryWriter, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}
		sourceFile, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(entryWriter, sourceFile)
		closeErr := sourceFile.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = zipWriter.Close()
		return err
	}
	return zipWriter.Close()
}

// backupLibrary mirrors the Immich photo library into <BackupRoot>/library using rsync
func (s *BackupService) backupLibrary(layout backupLayout, paths backupPaths, verifyChecksum bool) error {
	info, err := os.Stat(paths.libraryDir)
	if err != nil {
		return fmt.Errorf("library source is unavailable at %s: %w", paths.libraryDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("library source is not a directory: %s", paths.libraryDir)
	}
	if !pathWithin(layout.root, layout.libraryDir) {
		return fmt.Errorf("refusing to sync library outside backup root: %s", layout.libraryDir)
	}
	if err := ensureBackupDirectory(layout.root); err != nil {
		return err
	}
	if err := ensureBackupDirectory(layout.libraryDir); err != nil {
		return err
	}

	// A trailing slash mirrors the library contents into <BackupRoot>/library
	// and keeps --delete confined to that exact directory.
	source := paths.libraryDir
	if !strings.HasSuffix(source, string(filepath.Separator)) {
		source += string(filepath.Separator)
	}

	slog.Debug("Starting rsync for library backup", "source", source, "destination", layout.libraryDir, "verify", verifyChecksum)
	args := []string{"-a", "--info=progress2", "--delete"}
	if verifyChecksum {
		args = append(args, "--checksum")
		slog.Info("Verification enabled - using checksums for integrity check")
	}
	args = append(args, source, layout.libraryDir)
	slog.Debug("rsync", "args", strings.Join(args, " "))

	cmd := exec.Command("rsync", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("create rsync stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start rsync: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	scanner.Split(splitRsyncOutput)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		slog.Debug("Rsync output", "line", line)
		s.applyRsyncProgress(parseRsyncProgress(line))
	}
	if err := scanner.Err(); err != nil {
		slog.Warn("Error reading rsync progress output", "err", err)
	}

	if err := cmd.Wait(); err != nil {
		stderrText := strings.TrimSpace(stderr.String())
		slog.Error("Error running rsync for library backup", "err", err, "stderr", stderrText)
		if stderrText != "" {
			return fmt.Errorf("rsync failed: %w: %s", err, truncateText(stderrText, 2000))
		}
		return fmt.Errorf("rsync failed: %w", err)
	}

	slog.Info("Library backup completed successfully")
	return nil
}

type rsyncProgress struct {
	Percent       int
	HasPercent    bool
	Processed     int64
	Total         int64
	HasFileCounts bool
}

// parseRsyncProgress extracts percent and file counts from an rsync --info=progress2 line.
// Format example: "    123,456,789  45%  123.45MB/s    0:12:34 (xfr#123, to-chk=456/789)".
// Malformed fields are ignored so progress output can never fail a backup.
func parseRsyncProgress(line string) rsyncProgress {
	var progress rsyncProgress
	for _, field := range strings.Fields(line) {
		if !strings.HasSuffix(field, "%") {
			continue
		}
		if percent, err := strconv.Atoi(strings.TrimSuffix(field, "%")); err == nil {
			progress.Percent = percent
			progress.HasPercent = true
		}
	}
	if start := strings.Index(line, "to-chk="); start >= 0 {
		var remaining, total int64
		if _, err := fmt.Sscanf(line[start:], "to-chk=%d/%d", &remaining, &total); err == nil &&
			total >= 0 && remaining >= 0 && remaining <= total {
			progress.Total = total
			progress.Processed = total - remaining
			progress.HasFileCounts = true
		}
	}
	return progress
}

// splitRsyncOutput splits on both carriage returns and newlines because
// --info=progress2 updates lines in place.
func splitRsyncOutput(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (s *BackupService) applyRsyncProgress(progress rsyncProgress) {
	if !progress.HasPercent && !progress.HasFileCounts {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if progress.HasPercent {
		percent := progress.Percent
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		// Map rsync 0-100% into the library phase's 10-95% range.
		s.state.ProgressPercent = 10 + percent*85/100
		s.state.CurrentStep = fmt.Sprintf("Syncing library (%d%%)", percent)
		slog.Debug("Rsync progress updated", "percent", percent, "adjustedPercent", s.state.ProgressPercent)
	}
	if progress.HasFileCounts {
		s.state.ProcessedFiles = progress.Processed
		s.state.TotalFiles = progress.Total
		slog.Debug("Rsync file progress", "processed", progress.Processed, "total", progress.Total)
	}
}

func truncateText(text string, maxLen int) string {
	if len(text) <= maxLen {
		return text
	}
	return "..." + text[len(text)-maxLen:]
}

func getDiskFilesystem(disk string) (string, error) {
	cmd := exec.Command("lsblk", "-no", "FSTYPE", "/dev/"+disk)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("lsblk %s filesystem: %w: %s", disk, err, detail)
		}
		return "", fmt.Errorf("lsblk %s filesystem: %w", disk, err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed, nil
		}
	}
	return "", nil
}

func getDiskMountPoint(disk string) (string, error) {
	cmd := exec.Command("lsblk", "-no", "MOUNTPOINT", "/dev/"+disk)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("lsblk %s: %w: %s", disk, err, detail)
		}
		return "", fmt.Errorf("lsblk %s: %w", disk, err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed, nil
		}
	}
	return "", nil
}

func mountDisk(disk string) error {
	cmd := exec.Command("udisksctl", "mount", "-b", "/dev/"+disk)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("udisksctl mount %s: %w: %s", disk, err, detail)
		}
		return fmt.Errorf("udisksctl mount %s: %w", disk, err)
	}
	return nil
}

// unmountDisk safely unmounts the backup disk
func (s *BackupService) unmountDisk(disk string) error {
	slog.Debug("Unmounting disk", "disk", disk)
	cmd := exec.Command("udisksctl", "unmount", "-b", "/dev/"+disk)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		slog.Error("Error unmounting disk", "err", err, "stderr", detail)
		if detail != "" {
			return fmt.Errorf("udisksctl unmount %s: %w: %s", disk, err, detail)
		}
		return fmt.Errorf("udisksctl unmount %s: %w", disk, err)
	}
	slog.Info("Disk unmounted successfully")
	return nil
}

// LoadBackupHistory loads the backup history from JSON file
func LoadBackupHistory() (*BackupHistory, error) {
	return loadBackupHistoryFrom(config.BackupHistoryFile)
}

func loadBackupHistoryFrom(path string) (*BackupHistory, error) {
	slog.Debug("LoadBackupHistory()", "path", path)

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			slog.Debug("Backup history file does not exist, returning empty history")
			return &BackupHistory{Backups: []BackupHistoryEntry{}}, nil
		}
		slog.Error("Error reading backup history file", "path", path, "err", err)
		return nil, fmt.Errorf("read backup history %s: %w", path, err)
	}

	var history BackupHistory
	if err := json.Unmarshal(data, &history); err != nil {
		// Preserve evidence of the corrupt file so failures are not silently lost,
		// then start fresh so future backups can still record history.
		corruptPath := fmt.Sprintf("%s.corrupt-%s", path, time.Now().Format(configZipLayout))
		slog.Warn("Backup history file is corrupt; preserving it and starting fresh",
			"path", path, "preservedAs", corruptPath, "err", err)
		if renameErr := os.Rename(path, corruptPath); renameErr != nil {
			return nil, fmt.Errorf("backup history %s is corrupt (%v) and could not be moved aside: %w", path, err, renameErr)
		}
		return &BackupHistory{Backups: []BackupHistoryEntry{}}, nil
	}

	if history.Backups == nil {
		history.Backups = []BackupHistoryEntry{}
	}
	slog.Debug("Backup history loaded successfully", "entries", len(history.Backups))
	return &history, nil
}

// SaveBackupHistory saves the backup history to JSON file
func SaveBackupHistory(history *BackupHistory) error {
	return saveBackupHistoryTo(config.BackupHistoryFile, history)
}

func saveBackupHistoryTo(path string, history *BackupHistory) error {
	slog.Debug("SaveBackupHistory()", "path", path, "entries", len(history.Backups))

	// Auto-prune to keep last 100 entries
	if len(history.Backups) > maxBackupHistoryEntries {
		history.Backups = history.Backups[len(history.Backups)-maxBackupHistoryEntries:]
		slog.Debug("Pruned backup history to last 100 entries")
	}

	data, err := json.MarshalIndent(history, "", "  ")
	if err != nil {
		slog.Error("Error marshaling backup history", "err", err)
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("Error creating backup history directory", "dir", dir, "err", err)
		return fmt.Errorf("create backup history directory %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, ".backup-history-*.tmp")
	if err != nil {
		slog.Error("Error creating temporary backup history file", "dir", dir, "err", err)
		return fmt.Errorf("create temporary backup history file: %w", err)
	}
	tmpPath := tmpFile.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temporary backup history %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temporary backup history %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temporary backup history %s: %w", tmpPath, err)
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		return fmt.Errorf("set backup history permissions: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace backup history %s: %w", path, err)
	}
	removeTmp = false

	slog.Debug("Backup history saved successfully")
	return nil
}

// AddBackupEntry adds a new entry to the backup history
func AddBackupEntry(entry BackupHistoryEntry) error {
	slog.Debug("AddBackupEntry()", "status", entry.Status, "timestamp", entry.Timestamp)

	backupHistoryMu.Lock()
	defer backupHistoryMu.Unlock()

	history, err := LoadBackupHistory()
	if err != nil {
		return err
	}

	history.Backups = append(history.Backups, entry)

	return SaveBackupHistory(history)
}

// GetLastBackup returns the most recent backup entry, or nil if no backups exist
func GetLastBackup() (*BackupHistoryEntry, error) {
	history, err := LoadBackupHistory()
	if err != nil {
		return nil, err
	}

	if len(history.Backups) == 0 {
		return nil, nil
	}

	return &history.Backups[len(history.Backups)-1], nil
}
