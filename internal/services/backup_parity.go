package services

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// parityRedundancyPercent is fixed for v1. Parity protects the current
	// backup snapshot: the mirrored library tree and the new config/database zip.
	parityRedundancyPercent = 5

	// par2cmdline supports at most 32768 source blocks. Every non-empty file
	// needs at least one block, so keep each set well below that ceiling and
	// split larger libraries into numbered sets.
	parityMaxFilesPerSet = 20000

	parityStatusNotRequested = "not_requested"
	parityStatusNotRun       = "not_run"
	parityStatusSuccess      = "success"
	parityStatusFailed       = "failed"

	parityCommand          = "par2"
	paritySetBaseName      = "backup"
	parityTempPrefix       = ".backup-parity-"
	parityManifestGlob     = "nixmich-parity-files-*"
	parityIndexSuffix      = ".par2"
	parityVolumePattern    = ".vol"
	parityInstructionsName = "backup-parity.txt"
	parityInstructionsTemp = ".backup-parity-instructions-"
)

// canonicalParityArtifactPattern matches the only parity filenames this app
// writes at the backup root: backup.par2/backup.vol*.par2 for a single set, or
// backup-NNN.par2/backup-NNN.vol*.par2 when split into multiple sets.
var canonicalParityArtifactPattern = regexp.MustCompile(`^backup(?:-[0-9]+)?(?:\.vol[0-9]+\+[0-9]+)?\.par2$`)

// isManagedParityName reports whether name is one of the root-level files the
// parity phase owns and replaces on every run.
func isManagedParityName(name string) bool {
	return canonicalParityArtifactPattern.MatchString(name) || name == parityInstructionsName
}

type paritySetPlan struct {
	canonicalBase string
	files         []string
}

type stagedParityArtifact struct {
	staged         string
	final          string
	isIndex        bool
	isInstructions bool
}

// checkParityTool verifies that par2cmdline is available before a backup starts.
func checkParityTool() error {
	path, err := exec.LookPath(parityCommand)
	if err != nil {
		return fmt.Errorf("parity data requested but %s command not found in PATH (install par2cmdline or disable parity): %w", parityCommand, err)
	}
	slog.Debug("Parity tool available", "path", path)
	return nil
}

// parityStepMessage describes the optional parity phase for the status UI.
func parityStepMessage(current, total int) string {
	message := fmt.Sprintf("Generating %d%% parity data for backup snapshot", parityRedundancyPercent)
	if total > 1 {
		message = fmt.Sprintf("%s (set %d/%d)", message, current, total)
	}
	return message
}

// clearParityArtifacts removes canonical parity files from a previous run
// before this run writes a new snapshot. It only manages exact canonical
// names and never follows symlinks. Any failure (including non-regular
// artifacts) fails the run so a stale set cannot appear to protect the new
// snapshot.
func clearParityArtifacts(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("list parity artifacts in %s: %w", root, err)
	}

	for _, entry := range entries {
		if !isManagedParityName(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect parity artifact %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to manage non-regular parity artifact %s", path)
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove old parity artifact %s: %w", path, err)
		}
	}
	return nil
}

// ensureNoCanonicalParityArtifacts refuses to publish over existing canonical
// parity files. Staging and publishing still happen on the target filesystem.
func ensureNoCanonicalParityArtifacts(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("list backup root %s: %w", root, err)
	}
	var existing []string
	for _, entry := range entries {
		if isManagedParityName(entry.Name()) {
			existing = append(existing, entry.Name())
		}
	}
	if len(existing) > 0 {
		return fmt.Errorf("refusing to overwrite existing parity artifacts in %s: %s", root, strings.Join(existing, ", "))
	}
	return nil
}

func inspectParityRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path is a symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("path is not a regular file: %s", path)
	}
	return nil
}

// buildParitySetPlans enumerates the snapshot's regular files: every regular
// file under <BackupRoot>/library plus the newly created config zip. Symlinks
// and special files are skipped so parity never follows paths outside the root.
func buildParitySetPlans(layout backupLayout, configZipPath string, maxFilesPerSet int) ([]paritySetPlan, error) {
	if maxFilesPerSet <= 0 {
		maxFilesPerSet = parityMaxFilesPerSet
	}
	for _, dir := range []string{layout.root, layout.libraryDir, layout.configDir} {
		if err := ensureBackupDirectory(dir); err != nil {
			return nil, err
		}
	}

	configZipPath = filepath.Clean(configZipPath)
	if !pathWithin(layout.root, configZipPath) {
		return nil, fmt.Errorf("refusing to generate parity for config archive outside backup root: %s", configZipPath)
	}
	if filepath.Dir(configZipPath) != filepath.Clean(layout.configDir) {
		return nil, fmt.Errorf("parity config archive must be inside backup config directory: %s", configZipPath)
	}
	if err := inspectParityRegularFile(configZipPath); err != nil {
		return nil, fmt.Errorf("parity target is unavailable: %w", err)
	}
	configRel, err := filepath.Rel(layout.root, configZipPath)
	if err != nil {
		return nil, fmt.Errorf("resolve config archive path for parity: %w", err)
	}
	configRel = filepath.ToSlash(configRel)
	if strings.ContainsAny(configRel, "\r\n") {
		return nil, fmt.Errorf("cannot generate parity for filename containing a newline: %q", configRel)
	}

	files := []string{configRel}
	err = filepath.WalkDir(layout.libraryDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk library for parity: %w", walkErr)
		}
		if path == layout.libraryDir {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			slog.Debug("Skipping symlink during parity manifest build", "path", path)
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect library file for parity %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			slog.Debug("Skipping non-regular file during parity manifest build", "path", path)
			return nil
		}
		if !pathWithin(layout.root, path) {
			return fmt.Errorf("refusing to include library path outside backup root in parity: %s", path)
		}
		rel, err := filepath.Rel(layout.root, path)
		if err != nil {
			return fmt.Errorf("resolve library path for parity %s: %w", path, err)
		}
		rel = filepath.ToSlash(rel)
		if strings.ContainsAny(rel, "\r\n") {
			return fmt.Errorf("cannot generate parity for filename containing a newline: %q", rel)
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)

	setCount := (len(files) + maxFilesPerSet - 1) / maxFilesPerSet
	if setCount == 0 {
		return nil, fmt.Errorf("no regular files found for parity protection in %s", layout.root)
	}
	plans := make([]paritySetPlan, 0, setCount)
	for start := 0; start < len(files); start += maxFilesPerSet {
		end := start + maxFilesPerSet
		if end > len(files) {
			end = len(files)
		}
		base := paritySetBaseName
		if setCount > 1 {
			base = fmt.Sprintf("%s-%03d", paritySetBaseName, len(plans)+1)
		}
		plans = append(plans, paritySetPlan{
			canonicalBase: base,
			files:         append([]string(nil), files[start:end]...),
		})
	}
	return plans, nil
}

func writeParityManifest(files []string) (string, error) {
	manifest, err := os.CreateTemp("", parityManifestGlob)
	if err != nil {
		return "", fmt.Errorf("create parity manifest: %w", err)
	}
	manifestPath := manifest.Name()
	ok := false
	defer func() {
		if !ok {
			_ = manifest.Close()
			_ = os.Remove(manifestPath)
		}
	}()

	for _, name := range files {
		if strings.ContainsAny(name, "\r\n") {
			return "", fmt.Errorf("cannot generate parity for filename containing a newline: %q", name)
		}
		if _, err := manifest.WriteString(name + "\n"); err != nil {
			return "", fmt.Errorf("write parity manifest %s: %w", manifestPath, err)
		}
	}
	if err := manifest.Close(); err != nil {
		return "", fmt.Errorf("close parity manifest %s: %w", manifestPath, err)
	}
	ok = true
	return manifestPath, nil
}

// writeParityInstructions stages a human-readable summary at the backup root
// listing every PAR2 index in the generated snapshot set.
func writeParityInstructions(root string, plans []paritySetPlan, configZipPath string) (string, error) {
	file, err := os.CreateTemp(root, parityInstructionsTemp+"*")
	if err != nil {
		return "", fmt.Errorf("create parity instructions in %s: %w", root, err)
	}
	path := file.Name()
	ok := false
	defer func() {
		if !ok {
			_ = file.Close()
			_ = os.Remove(path)
		}
	}()

	var content strings.Builder
	fmt.Fprintf(&content, "Immich server backup - PAR2 parity instructions\n\n")
	fmt.Fprintf(&content, "Generated: %s\n", time.Now().Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&content, "Redundancy: %d%%\n", parityRedundancyPercent)
	fmt.Fprintf(&content, "Protected snapshot: every regular file under library/ plus config/%s\n\n", filepath.Base(configZipPath))
	content.WriteString("PAR2 index files:\n")
	for _, plan := range plans {
		fmt.Fprintf(&content, "  %s%s\n", plan.canonicalBase, parityIndexSuffix)
	}
	content.WriteString("\nVerify and repair each index from this backup root:\n")
	for _, plan := range plans {
		fmt.Fprintf(&content, "  par2 verify %s%s\n", plan.canonicalBase, parityIndexSuffix)
		fmt.Fprintf(&content, "  par2 repair %s%s\n", plan.canonicalBase, parityIndexSuffix)
	}
	content.WriteString("\nKeep every backup*.par2 file together. If this backup was split into numbered sets,\n")
	content.WriteString("verify/repair each backup-NNN.par2 index separately; the .vol*.par2 files are\n")
	content.WriteString("recovery volumes and are not index files. Repair may require free space, so copy\n")
	content.WriteString("the backup folder to writable storage first if needed.\n\n")
	content.WriteString("PAR2 repair tools:\n")
	content.WriteString("  - macOS: ModernPAR - https://github.com/smandable/ModernPAR\n")
	content.WriteString("  - Windows: MultiPar - https://github.com/Yutaka-Sawada/MultiPar\n")
	content.WriteString("             QuickPar - http://quickpar.org.uk/\n")
	content.WriteString("  - Linux: par2cmdline - https://github.com/Parchive/par2cmdline\n")

	if _, err := file.WriteString(content.String()); err != nil {
		return "", fmt.Errorf("write parity instructions %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("sync parity instructions %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close parity instructions %s: %w", path, err)
	}
	if err := inspectParityRegularFile(path); err != nil {
		return "", fmt.Errorf("parity instructions are invalid at %s: %w", path, err)
	}
	ok = true
	return path, nil
}

func reserveStagedParityBase(root string) (string, error) {
	file, err := os.CreateTemp(root, parityTempPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("reserve staging parity name in %s: %w", root, err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close staged parity placeholder %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("remove staged parity placeholder %s: %w", path, err)
	}
	return path, nil
}

func listStagedParityVolumes(root, stagedName string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list staged parity volumes in %s: %w", root, err)
	}
	prefix := stagedName + parityVolumePattern
	var matches []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), parityIndexSuffix) {
			matches = append(matches, filepath.Join(root, entry.Name()))
		}
	}
	sort.Strings(matches)
	return matches, nil
}

func cleanupStagedParity(root, stagedBase string) {
	paths := []string{stagedBase + parityIndexSuffix}
	volumes, err := listStagedParityVolumes(root, filepath.Base(stagedBase))
	if err != nil {
		slog.Warn("Failed to list staged parity volumes for cleanup", "base", stagedBase, "err", err)
	} else {
		paths = append(paths, volumes...)
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			slog.Warn("Failed to remove staged parity artifact", "path", path, "err", err)
		}
	}
}

func cleanupPublishedParity(paths []string) {
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Remove(paths[i]); err != nil && !os.IsNotExist(err) {
			slog.Warn("Failed to remove published parity artifact during rollback", "path", paths[i], "err", err)
		}
	}
}

// generateBackupParity creates the PAR2 set(s) for the current backup snapshot
// at the backup root using fixed 5% redundancy. Large snapshots are split into
// numbered sets to stay below par2cmdline's source-block limit. All outputs are
// staged and validated before publishing canonical backup*.par2 names.
func generateBackupParity(layout backupLayout, configZipPath string, progress func(current, total int)) error {
	return generateBackupParityWithLimit(layout, configZipPath, parityMaxFilesPerSet, progress)
}

func generateBackupParityWithLimit(layout backupLayout, configZipPath string, maxFilesPerSet int, progress func(current, total int)) error {
	plans, err := buildParitySetPlans(layout, configZipPath, maxFilesPerSet)
	if err != nil {
		return err
	}
	if err := ensureNoCanonicalParityArtifacts(layout.root); err != nil {
		return err
	}
	if err := checkWritableDir(layout.root); err != nil {
		return err
	}

	var (
		stagedBases []string
		staged      []stagedParityArtifact
	)
	cleanupAllStaged := func() {
		for _, base := range stagedBases {
			cleanupStagedParity(layout.root, base)
		}
		for _, artifact := range staged {
			if err := os.Remove(artifact.staged); err != nil && !os.IsNotExist(err) {
				slog.Warn("Failed to remove staged parity file during cleanup", "path", artifact.staged, "err", err)
			}
		}
	}

	for i, plan := range plans {
		if progress != nil {
			progress(i+1, len(plans))
		}

		stageBase, err := reserveStagedParityBase(layout.root)
		if err != nil {
			cleanupAllStaged()
			return err
		}
		stagedBases = append(stagedBases, stageBase)
		stageName := filepath.Base(stageBase)
		stageIndexName := stageName + parityIndexSuffix

		manifestPath, err := writeParityManifest(plan.files)
		if err != nil {
			cleanupAllStaged()
			return err
		}

		args := []string{
			"create",
			"-q",
			fmt.Sprintf("-r%d", parityRedundancyPercent),
			stageIndexName,
			"@" + manifestPath,
		}
		slog.Debug("Starting parity generation", "root", layout.root, "set", plan.canonicalBase, "files", len(plan.files), "args", strings.Join(args, " "))
		cmd := exec.Command(parityCommand, args...)
		cmd.Dir = layout.root
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output

		runErr := cmd.Run()
		if removeErr := os.Remove(manifestPath); removeErr != nil && !os.IsNotExist(removeErr) {
			slog.Warn("Failed to remove parity manifest", "path", manifestPath, "err", removeErr)
		}
		if runErr != nil {
			cleanupAllStaged()
			details := strings.TrimSpace(output.String())
			slog.Error("Parity generation failed", "set", plan.canonicalBase, "err", runErr, "output", truncateText(details, 2000))
			if details != "" {
				return fmt.Errorf("par2 create failed for set %s: %w: %s", plan.canonicalBase, runErr, truncateText(details, 2000))
			}
			return fmt.Errorf("par2 create failed for set %s: %w", plan.canonicalBase, runErr)
		}

		indexPath := stageBase + parityIndexSuffix
		if err := inspectParityRegularFile(indexPath); err != nil {
			cleanupAllStaged()
			return fmt.Errorf("par2 completed but index file is invalid at %s: %w", indexPath, err)
		}
		volumes, err := listStagedParityVolumes(layout.root, stageName)
		if err != nil {
			cleanupAllStaged()
			return err
		}
		if len(volumes) == 0 {
			cleanupAllStaged()
			return fmt.Errorf("par2 completed but no recovery volume files were found for set %s", plan.canonicalBase)
		}
		for _, volume := range volumes {
			if err := inspectParityRegularFile(volume); err != nil {
				cleanupAllStaged()
				return fmt.Errorf("par2 recovery volume is invalid at %s: %w", volume, err)
			}
		}

		canonicalBase := filepath.Join(layout.root, plan.canonicalBase)
		staged = append(staged, stagedParityArtifact{
			staged:  indexPath,
			final:   canonicalBase + parityIndexSuffix,
			isIndex: true,
		})
		for _, volume := range volumes {
			suffix := strings.TrimPrefix(filepath.Base(volume), stageName)
			staged = append(staged, stagedParityArtifact{
				staged: volume,
				final:  canonicalBase + suffix,
			})
		}
	}

	instructionsPath, err := writeParityInstructions(layout.root, plans, configZipPath)
	if err != nil {
		cleanupAllStaged()
		return err
	}
	staged = append(staged, stagedParityArtifact{
		staged:         instructionsPath,
		final:          filepath.Join(layout.root, parityInstructionsName),
		isInstructions: true,
	})

	if err := ensureNoCanonicalParityArtifacts(layout.root); err != nil {
		cleanupAllStaged()
		return err
	}

	var published []string
	publish := func(artifact stagedParityArtifact) error {
		if _, err := os.Lstat(artifact.final); err == nil {
			return fmt.Errorf("refusing to overwrite existing parity artifact %s", artifact.final)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect parity destination %s: %w", artifact.final, err)
		}
		if err := os.Rename(artifact.staged, artifact.final); err != nil {
			return fmt.Errorf("publish parity artifact %s: %w", artifact.final, err)
		}
		published = append(published, artifact.final)
		return nil
	}

	// Volumes first, indexes next, instructions last so an interrupted publish
	// never exposes a lone index without its recovery volumes or an
	// instructions file that points at missing sets.
	for _, artifact := range staged {
		if artifact.isIndex || artifact.isInstructions {
			continue
		}
		if err := publish(artifact); err != nil {
			cleanupPublishedParity(published)
			cleanupAllStaged()
			return err
		}
	}
	for _, artifact := range staged {
		if !artifact.isIndex {
			continue
		}
		if err := publish(artifact); err != nil {
			cleanupPublishedParity(published)
			cleanupAllStaged()
			return err
		}
	}
	for _, artifact := range staged {
		if !artifact.isInstructions {
			continue
		}
		if err := publish(artifact); err != nil {
			cleanupPublishedParity(published)
			cleanupAllStaged()
			return err
		}
	}

	totalFiles := 0
	for _, plan := range plans {
		totalFiles += len(plan.files)
	}
	slog.Info("Parity data generated successfully",
		"sets", len(plans),
		"files", totalFiles,
		"redundancyPercent", parityRedundancyPercent)
	return nil
}
