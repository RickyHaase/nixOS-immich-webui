package services

import (
	"bytes"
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
// inside the backup root. Keeping the .par2 files beside the protected archive
// means PAR2 clients resolve the stored filename without any basepath setup.
func generateParity(layout backupLayout, archivePath string) error {
	archivePath = filepath.Clean(archivePath)
	if !pathWithin(layout.root, archivePath) {
		return fmt.Errorf("refusing to generate parity outside backup root: %s", archivePath)
	}

	archiveInfo, err := os.Stat(archivePath)
	if err != nil {
		return fmt.Errorf("parity target is unavailable: %w", err)
	}
	if !archiveInfo.Mode().IsRegular() {
		return fmt.Errorf("parity target is not a regular file: %s", archivePath)
	}

	archiveDir := filepath.Dir(archivePath)
	if archiveDir != filepath.Clean(layout.root) && !pathWithin(layout.root, archiveDir) {
		return fmt.Errorf("refusing to write parity outside backup root: %s", archiveDir)
	}
	if err := checkWritableDir(archiveDir); err != nil {
		return err
	}

	archiveName := filepath.Base(archivePath)
	par2IndexName := archiveName + ".par2"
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
		details := strings.TrimSpace(output.String())
		slog.Error("Parity generation failed", "archive", archiveName, "err", err, "output", truncateText(details, 2000))
		if details != "" {
			return fmt.Errorf("par2 create failed: %w: %s", err, truncateText(details, 2000))
		}
		return fmt.Errorf("par2 create failed: %w", err)
	}

	indexInfo, err := os.Stat(filepath.Join(archiveDir, par2IndexName))
	if err != nil {
		return fmt.Errorf("par2 completed but index file is missing at %s: %w", filepath.Join(archiveDir, par2IndexName), err)
	}
	if !indexInfo.Mode().IsRegular() {
		return fmt.Errorf("par2 index is not a regular file: %s", filepath.Join(archiveDir, par2IndexName))
	}

	slog.Info("Parity data generated successfully",
		"archive", archiveName,
		"index", par2IndexName,
		"redundancyPercent", parityRedundancyPercent)
	return nil
}
