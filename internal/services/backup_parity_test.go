package services

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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

func TestGenerateParityRunsPar2NextToArchive(t *testing.T) {
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archiveName := "config-20260101-120000.zip"
	archivePath := filepath.Join(layout.configDir, archiveName)
	writeTestFile(t, archivePath, "archive contents")

	logPath := installFakePar2(t, ": > \"$5\"\n: > \"$6.vol0+1.par2\"\n")
	if err := generateParity(layout, archivePath); err != nil {
		t.Fatalf("generateParity returned error: %v", err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake par2 log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
	want := []string{
		layout.configDir,
		"create",
		"-q",
		"-n1",
		"-r10",
		archiveName + ".par2",
		archiveName,
	}
	if len(lines) != len(want) {
		t.Fatalf("par2 invocation = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("par2 invocation = %q, want %q", lines, want)
		}
	}
	if info, err := os.Stat(archivePath + ".par2"); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("parity index was not created: %v", err)
	}
	if info, err := os.Stat(archivePath + ".vol0+1.par2"); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("parity recovery volume was not created: %v", err)
	}
}

func TestGenerateParityRejectsOutsideBackupRoot(t *testing.T) {
	mountPoint := t.TempDir()
	layout, err := resolveBackupLayout(mountPoint)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(mountPoint, "outside.zip")
	writeTestFile(t, outside, "outside")
	if err := generateParity(layout, outside); err == nil || !strings.Contains(err.Error(), "outside backup root") {
		t.Fatalf("generateParity outside root error = %v", err)
	}
}

func TestGenerateParityFailureIncludesDetails(t *testing.T) {
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, archivePath, "archive contents")

	installFakePar2(t, ": > \"$5\"\n: > \"$6.vol0+1.par2\"\necho 'simulated par2 failure' >&2\nexit 1\n")
	err = generateParity(layout, archivePath)
	if err == nil || !strings.Contains(err.Error(), "par2 create failed") || !strings.Contains(err.Error(), "simulated par2 failure") {
		t.Fatalf("generateParity failure error = %v", err)
	}
	leftovers, err := filepath.Glob(archivePath + "*.par2")
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("parity failure left artifacts behind: %v", leftovers)
	}
}

func TestGenerateParityRequiresIndexFile(t *testing.T) {
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, archivePath, "archive contents")

	installFakePar2(t, ": # exit 0 without creating the index file\n")
	err = generateParity(layout, archivePath)
	if err == nil || !strings.Contains(err.Error(), "index file is missing") {
		t.Fatalf("generateParity missing index error = %v", err)
	}
}

func TestGenerateParityRequiresRecoveryVolume(t *testing.T) {
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, archivePath, "archive contents")

	installFakePar2(t, ": > \"$5\"\n")
	err = generateParity(layout, archivePath)
	if err == nil || !strings.Contains(err.Error(), "no recovery volume files") {
		t.Fatalf("generateParity missing recovery volume error = %v", err)
	}
}

func TestGenerateParityRefusesExistingArtifacts(t *testing.T) {
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, archivePath, "archive contents")
	existingPath := archivePath + ".par2"
	writeTestFile(t, existingPath, "existing parity")

	installFakePar2(t, ": > \"$5\"\n: > \"$6.vol0+1.par2\"\n")
	err = generateParity(layout, archivePath)
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite existing parity files") {
		t.Fatalf("generateParity existing artifact error = %v", err)
	}
	if data, err := os.ReadFile(existingPath); err != nil || string(data) != "existing parity" {
		t.Fatalf("existing parity file was modified: %q, %v", data, err)
	}
}

func TestGenerateParityRejectsSymlinkedConfigDir(t *testing.T) {
	mount := t.TempDir()
	layout, err := resolveBackupLayout(mount)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(layout.root, 0755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, layout.configDir); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	archivePath := filepath.Join(layout.configDir, "config-20260101-120000.zip")
	writeTestFile(t, archivePath, "archive contents")

	installFakePar2(t, ": > \"$5\"\n: > \"$6.vol0+1.par2\"\n")
	if err := generateParity(layout, archivePath); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("generateParity symlink error = %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(outside, "*.par2"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("generateParity wrote outside backup root: %v", leftovers)
	}
}

func TestCheckParityToolMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := checkParityTool(); err == nil || !strings.Contains(err.Error(), "par2 command not found") {
		t.Fatalf("checkParityTool error = %v", err)
	}
}

func TestGenerateParityWithRealPar2RepairsDamage(t *testing.T) {
	if _, err := exec.LookPath("par2"); err != nil {
		t.Skip("par2 not available")
	}
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.configDir, 0755); err != nil {
		t.Fatal(err)
	}
	archiveName := "config-20260101-120000.zip"
	archivePath := filepath.Join(layout.configDir, archiveName)
	original := bytes.Repeat([]byte("Immich parity test payload 0123456789\n"), 8192)
	if err := os.WriteFile(archivePath, original, 0644); err != nil {
		t.Fatal(err)
	}

	if err := generateParity(layout, archivePath); err != nil {
		t.Fatalf("generateParity returned error: %v", err)
	}
	matches, err := filepath.Glob(archivePath + "*.par2")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) < 2 {
		t.Fatalf("expected index plus recovery volume, got %v", matches)
	}

	damaged := append([]byte(nil), original...)
	damaged[len(damaged)/2] ^= 0xff
	if err := os.WriteFile(archivePath, damaged, 0644); err != nil {
		t.Fatal(err)
	}

	repair := exec.Command("par2", "repair", "-q", archiveName+".par2")
	repair.Dir = layout.configDir
	output, err := repair.CombinedOutput()
	if err != nil {
		t.Fatalf("par2 repair failed: %v: %s", err, output)
	}
	repaired, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(repaired, original) {
		t.Fatal("par2 repair did not restore the original archive bytes")
	}
}
