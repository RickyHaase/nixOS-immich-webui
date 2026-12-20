package services

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func installFakePar2(t *testing.T, scriptBody string) (logPath string) {
	t.Helper()
	binDir := t.TempDir()
	logPath = filepath.Join(t.TempDir(), "par2.log")
	scriptPath := filepath.Join(binDir, "par2")
	content := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$PWD\" > \"$FAKE_PAR2_LOG\"\n" +
		"for arg in \"$@\"; do printf '%s\\n' \"$arg\" >> \"$FAKE_PAR2_LOG\"; done\n" +
		scriptBody
	if err := os.WriteFile(scriptPath, []byte(content), 0755); err != nil {
		t.Fatalf("write fake par2: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_PAR2_LOG", logPath)
	return logPath
}

func makeParitySnapshot(t *testing.T) (backupLayout, string) {
	t.Helper()
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(layout.libraryDir, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(layout.libraryDir, "a.jpg"), "a")
	writeTestFile(t, filepath.Join(layout.libraryDir, "nested", "b.jpg"), "b")
	configZip := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, configZip, "archive contents")
	return layout, configZip
}

func fakePar2CreateStandardOutput() string {
	return "stage_index=\"$4\"; stage_base=\"${4%.par2}\"\n" +
		": > \"$stage_index\"\n" +
		": > \"${stage_base}.vol0+1.par2\"\n"
}

func TestGenerateBackupParityCreatesRootSnapshotSet(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	outside := filepath.Join(t.TempDir(), "outside.jpg")
	writeTestFile(t, outside, "outside")
	if err := os.Symlink(outside, filepath.Join(layout.libraryDir, "linked.jpg")); err != nil {
		t.Logf("cannot create symlink (skipping symlink assertion): %v", err)
	}

	manifestCopy := filepath.Join(t.TempDir(), "manifest.txt")
	t.Setenv("FAKE_PAR2_MANIFEST", manifestCopy)
	logPath := installFakePar2(t, fakePar2CreateStandardOutput()+"cp \"${5#@}\" \"$FAKE_PAR2_MANIFEST\"\n")
	if err := generateBackupParity(layout, configZip, nil); err != nil {
		t.Fatalf("generateBackupParity returned error: %v", err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake par2 log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
	if len(lines) != 6 {
		t.Fatalf("par2 invocation lines = %q, want 6 lines", lines)
	}
	if lines[0] != layout.root || lines[1] != "create" || lines[2] != "-q" || lines[3] != "-r5" {
		t.Fatalf("par2 invocation prefix = %q", lines[:4])
	}
	if !regexp.MustCompile(`^\.backup-parity-[0-9]+\.par2$`).MatchString(lines[4]) {
		t.Fatalf("par2 staged index = %q", lines[4])
	}
	if !strings.HasPrefix(lines[5], "@") || !strings.Contains(lines[5], "nixmich-parity-files-") {
		t.Fatalf("par2 manifest argument = %q", lines[5])
	}

	manifest, err := os.ReadFile(manifestCopy)
	if err != nil {
		t.Fatalf("read captured manifest: %v", err)
	}
	wantManifest := "config/config-20260101-120000.zip\nlibrary/a.jpg\nlibrary/nested/b.jpg\n"
	if string(manifest) != wantManifest {
		t.Fatalf("parity manifest = %q, want %q", manifest, wantManifest)
	}

	for _, name := range []string{"backup.par2", "backup.vol0+1.par2", "backup-parity.txt"} {
		info, err := os.Stat(filepath.Join(layout.root, name))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected regular parity artifact %s: %v", name, err)
		}
	}
	instructions, err := os.ReadFile(filepath.Join(layout.root, "backup-parity.txt"))
	if err != nil {
		t.Fatalf("read parity instructions: %v", err)
	}
	for _, want := range []string{
		"Redundancy: 5%",
		"config/config-20260101-120000.zip",
		"backup.par2",
		"par2 verify backup.par2",
		"par2 repair backup.par2",
	} {
		if !strings.Contains(string(instructions), want) {
			t.Errorf("parity instructions missing %q: %s", want, instructions)
		}
	}
	if matches, err := filepath.Glob(filepath.Join(layout.root, ".backup-parity-*")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("staged parity files left behind: %v", matches)
	}
	if matches, err := filepath.Glob(filepath.Join(layout.configDir, "*.par2")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("parity should not be written inside config/: %v", matches)
	}
}

func TestBuildParitySetPlansSplitsAndSkipsSymlinks(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	outside := filepath.Join(t.TempDir(), "outside.jpg")
	writeTestFile(t, outside, "outside")
	symlinkCreated := os.Symlink(outside, filepath.Join(layout.libraryDir, "linked.jpg")) == nil

	plans, err := buildParitySetPlans(layout, configZip, 2)
	if err != nil {
		t.Fatalf("buildParitySetPlans returned error: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans = %d, want 2", len(plans))
	}
	if plans[0].canonicalBase != "backup-001" || plans[1].canonicalBase != "backup-002" {
		t.Fatalf("canonical bases = %q, %q", plans[0].canonicalBase, plans[1].canonicalBase)
	}
	wantFirst := []string{"config/config-20260101-120000.zip", "library/a.jpg"}
	wantSecond := []string{"library/nested/b.jpg"}
	if strings.Join(plans[0].files, ",") != strings.Join(wantFirst, ",") {
		t.Fatalf("first plan files = %v, want %v", plans[0].files, wantFirst)
	}
	if strings.Join(plans[1].files, ",") != strings.Join(wantSecond, ",") {
		t.Fatalf("second plan files = %v, want %v", plans[1].files, wantSecond)
	}
	if symlinkCreated && strings.Contains(strings.Join(append(plans[0].files, plans[1].files...), "\n"), "linked.jpg") {
		t.Fatal("parity manifest included a library symlink")
	}

	single, err := buildParitySetPlans(layout, configZip, parityMaxFilesPerSet)
	if err != nil {
		t.Fatal(err)
	}
	if len(single) != 1 || single[0].canonicalBase != "backup" {
		t.Fatalf("single plan = %+v", single)
	}
}

func TestGenerateBackupParitySplitsLargeSnapshots(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	installFakePar2(t, fakePar2CreateStandardOutput())

	var progress [][2]int
	callback := func(current, total int) {
		progress = append(progress, [2]int{current, total})
	}
	if err := generateBackupParityWithLimit(layout, configZip, 2, callback); err != nil {
		t.Fatalf("generateBackupParityWithLimit returned error: %v", err)
	}
	if len(progress) != 2 || progress[0] != [2]int{1, 2} || progress[1] != [2]int{2, 2} {
		t.Fatalf("progress callbacks = %v", progress)
	}
	for _, name := range []string{
		"backup-001.par2",
		"backup-001.vol0+1.par2",
		"backup-002.par2",
		"backup-002.vol0+1.par2",
	} {
		if info, err := os.Stat(filepath.Join(layout.root, name)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected grouped parity artifact %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(layout.root, "backup.par2")); !os.IsNotExist(err) {
		t.Fatalf("single-set index should not exist for grouped run: %v", err)
	}
	instructions, err := os.ReadFile(filepath.Join(layout.root, "backup-parity.txt"))
	if err != nil {
		t.Fatalf("read grouped parity instructions: %v", err)
	}
	for _, want := range []string{
		"backup-001.par2",
		"backup-002.par2",
		"par2 verify backup-001.par2",
		"par2 verify backup-002.par2",
	} {
		if !strings.Contains(string(instructions), want) {
			t.Errorf("grouped parity instructions missing %q: %s", want, instructions)
		}
	}
}

func TestGenerateBackupParityRejectsOutsideBackupRoot(t *testing.T) {
	mount := t.TempDir()
	layout, err := resolveBackupLayout(mount)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.libraryDir, 0755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(mount, "outside.zip")
	writeTestFile(t, outside, "outside")
	if err := generateBackupParity(layout, outside, nil); err == nil || !strings.Contains(err.Error(), "outside backup root") {
		t.Fatalf("generateBackupParity outside root error = %v", err)
	}
}

func TestGenerateBackupParityFailureCleansStagedArtifacts(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	installFakePar2(t, fakePar2CreateStandardOutput()+"echo 'simulated par2 failure' >&2\nexit 1\n")

	err := generateBackupParity(layout, configZip, nil)
	if err == nil || !strings.Contains(err.Error(), "par2 create failed") || !strings.Contains(err.Error(), "simulated par2 failure") {
		t.Fatalf("generateBackupParity failure error = %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(layout.root, ".backup-parity-*")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("parity failure left staged artifacts behind: %v", matches)
	}
	if _, err := os.Stat(filepath.Join(layout.root, "backup.par2")); !os.IsNotExist(err) {
		t.Fatalf("failed parity generation published canonical index: %v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.root, "backup-parity.txt")); !os.IsNotExist(err) {
		t.Fatalf("failed parity generation published instructions: %v", err)
	}
}

func TestGenerateBackupParityRequiresIndexFile(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	installFakePar2(t, ": # exit 0 without creating the index file\n")

	err := generateBackupParity(layout, configZip, nil)
	if err == nil || !strings.Contains(err.Error(), "index file is invalid") {
		t.Fatalf("generateBackupParity missing index error = %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(layout.root, ".backup-parity-*")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("missing-index failure left staged artifacts behind: %v", matches)
	}
}

func TestGenerateBackupParityRequiresRecoveryVolume(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	installFakePar2(t, "stage_index=\"$4\"\n: > \"$stage_index\"\n")

	err := generateBackupParity(layout, configZip, nil)
	if err == nil || !strings.Contains(err.Error(), "no recovery volume files") {
		t.Fatalf("generateBackupParity missing recovery volume error = %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(layout.root, ".backup-parity-*")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("missing-volume failure left staged artifacts behind: %v", matches)
	}
}

func TestGenerateBackupParityRefusesExistingArtifacts(t *testing.T) {
	layout, configZip := makeParitySnapshot(t)
	existingPath := filepath.Join(layout.root, "backup.par2")
	writeTestFile(t, existingPath, "existing parity")

	installFakePar2(t, fakePar2CreateStandardOutput())
	err := generateBackupParity(layout, configZip, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite existing parity artifacts") {
		t.Fatalf("generateBackupParity existing artifact error = %v", err)
	}
	if data, err := os.ReadFile(existingPath); err != nil || string(data) != "existing parity" {
		t.Fatalf("existing parity file was modified: %q, %v", data, err)
	}
}

func TestGenerateBackupParityRejectsSymlinkedConfigDir(t *testing.T) {
	mount := t.TempDir()
	root := filepath.Join(mount, BackupRootName)
	if err := os.MkdirAll(filepath.Join(root, libraryDirName), 0755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	configDir := filepath.Join(root, configDirName)
	if err := os.Symlink(outside, configDir); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	layout := backupLayout{
		mountPoint: mount,
		root:       root,
		libraryDir: filepath.Join(root, libraryDirName),
		configDir:  configDir,
	}
	configZip := filepath.Join(configDir, "config-20260101-120000.zip")

	installFakePar2(t, fakePar2CreateStandardOutput())
	if err := generateBackupParity(layout, configZip, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("generateBackupParity symlink error = %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(outside, "*.par2")); err != nil {
		t.Fatal(err)
	} else if len(matches) != 0 {
		t.Fatalf("generateBackupParity wrote outside backup root: %v", matches)
	}
}

func TestClearParityArtifactsRemovesOnlyCanonicalRegularFiles(t *testing.T) {
	root := t.TempDir()
	managed := []string{
		"backup.par2",
		"backup.vol0+1.par2",
		"backup-001.par2",
		"backup-001.vol00+01.par2",
		"backup-parity.txt",
	}
	for _, name := range managed {
		writeTestFile(t, filepath.Join(root, name), name)
	}
	untouched := []string{
		"backup-notes.par2",
		"backup.volX.par2",
		".backup-parity-123.par2",
		"backup-parity-notes.txt",
	}
	for _, name := range untouched {
		writeTestFile(t, filepath.Join(root, name), name)
	}

	if err := clearParityArtifacts(root); err != nil {
		t.Fatalf("clearParityArtifacts returned error: %v", err)
	}
	for _, name := range managed {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("managed parity artifact %s was not removed: %v", name, err)
		}
	}
	for _, name := range untouched {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("unrelated file %s was removed: %v", name, err)
		}
	}
}

func TestClearParityArtifactsRejectsDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "backup-002.par2")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}

	if err := clearParityArtifacts(root); err == nil || !strings.Contains(err.Error(), "non-regular parity artifact") {
		t.Fatalf("clearParityArtifacts directory error = %v", err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("cleanup should leave non-regular artifact untouched: %v", err)
	}
}

func TestClearParityArtifactsRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.par2")
	writeTestFile(t, outside, "outside")
	if err := os.Symlink(outside, filepath.Join(root, "backup.par2")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	if err := clearParityArtifacts(root); err == nil || !strings.Contains(err.Error(), "non-regular parity artifact") {
		t.Fatalf("clearParityArtifacts symlink error = %v", err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
		t.Fatalf("outside symlink target was modified: %q, %v", data, err)
	}
}

func TestCheckParityToolMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := checkParityTool(); err == nil || !strings.Contains(err.Error(), "par2 command not found") {
		t.Fatalf("checkParityTool error = %v", err)
	}
}

func TestGenerateBackupParityWithRealPar2RepairsDamage(t *testing.T) {
	if _, err := exec.LookPath("par2"); err != nil {
		t.Skip("par2 not available")
	}
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(layout.libraryDir, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}

	photoOriginal := bytes.Repeat([]byte("Immich parity photo payload 0123456789\n"), 4096)
	extraOriginal := bytes.Repeat([]byte("Immich parity extra payload 9876543210\n"), 2048)
	zipOriginal := bytes.Repeat([]byte("PK immich parity config payload\n"), 3072)
	tinyOriginal := []byte("tiny photo")
	photoPath := filepath.Join(layout.libraryDir, "nested", "photo.jpg")
	extraPath := filepath.Join(layout.libraryDir, "extra.jpg")
	tinyPath := filepath.Join(layout.libraryDir, "tiny.jpg")
	configZip := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	for path, data := range map[string][]byte{
		photoPath: photoOriginal,
		extraPath: extraOriginal,
		tinyPath:  tinyOriginal,
		configZip: zipOriginal,
	} {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := generateBackupParity(layout, configZip, nil); err != nil {
		t.Fatalf("generateBackupParity returned error: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(layout.root, "backup*.par2"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) < 2 {
		t.Fatalf("expected index plus recovery volume at backup root, got %v", matches)
	}

	damagedPhoto := append([]byte(nil), photoOriginal...)
	damagedPhoto[len(damagedPhoto)/2] ^= 0xff
	if err := os.WriteFile(photoPath, damagedPhoto, 0644); err != nil {
		t.Fatal(err)
	}
	damagedZip := append([]byte(nil), zipOriginal...)
	damagedZip[len(damagedZip)/3] ^= 0xff
	if err := os.WriteFile(configZip, damagedZip, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tinyPath); err != nil {
		t.Fatal(err)
	}

	repair := exec.Command("par2", "repair", "-q", "backup.par2")
	repair.Dir = layout.root
	output, err := repair.CombinedOutput()
	if err != nil {
		t.Fatalf("par2 repair failed: %v: %s", err, output)
	}
	checks := map[string][]byte{
		photoPath: photoOriginal,
		tinyPath:  tinyOriginal,
		configZip: zipOriginal,
	}
	for path, want := range checks {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read repaired file %s: %v", path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("par2 repair did not restore original bytes for %s", path)
		}
	}
}
