package services

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// parityRedundancyPercent is fixed for v1. Parity protects the newly
	// created config/database archive only, keeping cost small and bounded.
	parityRedundancyPercent = 10

	parityStatusNotRequested = "not_requested"
	parityStatusNotRun       = "not_run"
	parityStatusSuccess      = "success"
	parityStatusFailed       = "failed"

	parityCommand = "par2"
)

// checkParityTool verifies that par2cmdline is available before a backup starts.
func checkParityTool() error {
	path, err := exec.LookPath(parityCommand)
	if err != nil {
		return fmt.Errorf("parity data requested but %s command not found in PATH (install par2cmdline or disable parity): %w", parityCommand, err)
	}
	slog.Debug("Parity tool available", "path", path)
	return nil
}

// generateParity creates a PAR2 recovery set next to archivePath, which must be
// the newly created config archive inside the backup root. Keeping the .par2
// files beside the protected archive means PAR2 clients resolve the stored
// filename without any basepath setup.
func generateParity(layout backupLayout, archivePath string) error {
	archivePath = filepath.Clean(archivePath)
	if !pathWithin(layout.root, archivePath) {
		return fmt.Errorf("refusing to generate parity outside backup root: %s", archivePath)
	}
	archiveDir := filepath.Dir(archivePath)
	if archiveDir != filepath.Clean(layout.configDir) {
		return fmt.Errorf("parity archive must be inside backup config directory: %s", archivePath)
	}
	if err := ensureBackupDirectory(layout.root); err != nil {
		return err
	}
	if err := ensureBackupDirectory(archiveDir); err != nil {
		return err
	}

	archiveInfo, err := os.Lstat(archivePath)
	if err != nil {
		return fmt.Errorf("parity target is unavailable: %w", err)
	}
	if archiveInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("parity target is a symlink: %s", archivePath)
	}
	if !archiveInfo.Mode().IsRegular() {
		return fmt.Errorf("parity target is not a regular file: %s", archivePath)
	}
	if err := checkWritableDir(archiveDir); err != nil {
		return err
	}

	archiveName := filepath.Base(archivePath)
	par2IndexName := archiveName + ".par2"
	existing, err := filepath.Glob(filepath.Join(archiveDir, archiveName+"*.par2"))
	if err != nil {
		return fmt.Errorf("check existing parity files for %s: %w", archiveName, err)
	}
	if len(existing) > 0 {
		return fmt.Errorf("refusing to overwrite existing parity files for %s: %s", archiveName, strings.Join(existing, ", "))
	}

	args := []string{
		"create",
		"-q",
		"-n1",
		fmt.Sprintf("-r%d", parityRedundancyPercent),
		par2IndexName,
		archiveName,
	}

	slog.Debug("Starting parity generation", "dir", archiveDir, "args", strings.Join(args, " "))
	cmd := exec.Command(parityCommand, args...)
	cmd.Dir = archiveDir
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Run(); err != nil {
		removeParityArtifacts(archiveDir, archiveName)
		details := strings.TrimSpace(output.String())
		slog.Error("Parity generation failed", "archive", archiveName, "err", err, "output", truncateText(details, 2000))
		if details != "" {
			return fmt.Errorf("par2 create failed: %w: %s", err, truncateText(details, 2000))
		}
		return fmt.Errorf("par2 create failed: %w", err)
	}

	indexPath := filepath.Join(archiveDir, par2IndexName)
	indexInfo, err := os.Lstat(indexPath)
	if err != nil {
		removeParityArtifacts(archiveDir, archiveName)
		return fmt.Errorf("par2 completed but index file is missing at %s: %w", indexPath, err)
	}
	if !indexInfo.Mode().IsRegular() {
		removeParityArtifacts(archiveDir, archiveName)
		return fmt.Errorf("par2 index is not a regular file: %s", indexPath)
	}

	volumes, err := filepath.Glob(filepath.Join(archiveDir, archiveName+".vol*.par2"))
	if err != nil {
		removeParityArtifacts(archiveDir, archiveName)
		return fmt.Errorf("list parity recovery volumes for %s: %w", archiveName, err)
	}
	if len(volumes) == 0 {
		removeParityArtifacts(archiveDir, archiveName)
		return fmt.Errorf("par2 completed but no recovery volume files were found in %s", archiveDir)
	}
	for _, volume := range volumes {
		info, err := os.Lstat(volume)
		if err != nil {
			removeParityArtifacts(archiveDir, archiveName)
			return fmt.Errorf("inspect parity recovery volume %s: %w", volume, err)
		}
		if !info.Mode().IsRegular() {
			removeParityArtifacts(archiveDir, archiveName)
			return fmt.Errorf("parity recovery volume is not a regular file: %s", volume)
		}
	}

	slog.Info("Parity data generated successfully",
		"archive", archiveName,
		"index", par2IndexName,
		"recoveryVolumes", len(volumes),
		"redundancyPercent", parityRedundancyPercent)
	return nil
}

// removeParityArtifacts cleans up index/recovery files created for archiveName.
// os.Remove deletes symlinks themselves rather than following them.
func removeParityArtifacts(dir, archiveName string) {
	patterns := []string{
		archiveName + ".par2",
		archiveName + ".vol*.par2",
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			slog.Warn("Failed to list parity artifacts for cleanup", "dir", dir, "pattern", pattern, "err", err)
			continue
		}
		for _, path := range matches {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("Failed to remove parity artifact", "path", path, "err", err)
			}
		}
	}
}
