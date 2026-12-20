package services

import (
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("create parent directory for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write test file %s: %v", path, err)
	}
}

func makeValidBackupPaths(t *testing.T) (backupPaths, string) {
	t.Helper()
	base := t.TempDir()
	paths := backupPaths{
		libraryDir:   filepath.Join(base, "tank", "immich", "library"),
		dbBackupsDir: filepath.Join(base, "tank", "immich", "backups"),
		nixDir:       filepath.Join(base, "etc", "nixos"),
		nixConfig:    filepath.Join(base, "etc", "nixos", "nixconfig.json"),
		immichConfig: filepath.Join(base, "tank", "immich", "immich-config.json"),
		composeFile:  filepath.Join(base, "tank", "immich-compose", "docker-compose.yml"),
		envFile:      filepath.Join(base, "tank", "immich-compose", ".env"),
	}
	if err := os.MkdirAll(paths.libraryDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.dbBackupsDir, 0755); err != nil {
		t.Fatal(err)
	}
	dumpPath := filepath.Join(paths.dbBackupsDir, "dump.sql.gz")
	writeTestFile(t, dumpPath, "dump")
	writeTestFile(t, paths.nixConfig, "{}")
	writeTestFile(t, paths.immichConfig, "{}")
	writeTestFile(t, paths.composeFile, "services: {}")
	writeTestFile(t, paths.envFile, "KEY=value")
	writeTestFile(t, filepath.Join(paths.nixDir, "configuration.nix"), "{ }")
	writeTestFile(t, filepath.Join(paths.nixDir, "immich.nix"), "{ }")
	return paths, dumpPath
}

func TestResolveBackupLayout(t *testing.T) {
	mount := t.TempDir()
	layout, err := resolveBackupLayout("  " + mount + " \n")
	if err != nil {
		t.Fatalf("resolveBackupLayout returned error: %v", err)
	}
	resolvedMount, err := filepath.EvalSymlinks(mount)
	if err != nil {
		t.Fatal(err)
	}
	if layout.mountPoint != resolvedMount {
		t.Fatalf("mountPoint = %q, want %q", layout.mountPoint, resolvedMount)
	}
	if layout.root != filepath.Join(resolvedMount, BackupRootName) {
		t.Fatalf("root = %q", layout.root)
	}
	if layout.libraryDir != filepath.Join(resolvedMount, BackupRootName, libraryDirName) {
		t.Fatalf("libraryDir = %q", layout.libraryDir)
	}
	if layout.configDir != filepath.Join(resolvedMount, BackupRootName, configDirName) {
		t.Fatalf("configDir = %q", layout.configDir)
	}

	for _, mountPoint := range []string{"", "   ", "media/usb", "/", "/..", filepath.Join(t.TempDir(), "missing")} {
		if _, err := resolveBackupLayout(mountPoint); err == nil {
			t.Errorf("resolveBackupLayout(%q) succeeded, want error", mountPoint)
		}
	}
}

func TestResolveBackupLayoutRejectsSymlinkedBackupPaths(t *testing.T) {
	outside := t.TempDir()

	t.Run("backup root symlink", func(t *testing.T) {
		mount := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(mount, BackupRootName)); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		if _, err := resolveBackupLayout(mount); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("resolveBackupLayout symlink error = %v", err)
		}
	})

	for _, entry := range []string{libraryDirName, configDirName} {
		t.Run(entry+" symlink", func(t *testing.T) {
			mount := t.TempDir()
			root := filepath.Join(mount, BackupRootName)
			if err := os.Mkdir(root, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, entry)); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			if _, err := resolveBackupLayout(mount); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("resolveBackupLayout symlink error = %v", err)
			}
		})
	}
}

func TestValidateDiskIdentifier(t *testing.T) {
	for _, disk := range []string{"sda1", "nvme0n1p1", "mmcblk0p1"} {
		if err := validateDiskIdentifier(disk); err != nil {
			t.Errorf("validateDiskIdentifier(%q) returned error: %v", disk, err)
		}
	}
	for _, disk := range []string{"", " sda1", "sda1 ", ".", "..", "sda/1", `sda\1`} {
		if err := validateDiskIdentifier(disk); err == nil {
			t.Errorf("validateDiskIdentifier(%q) succeeded, want error", disk)
		}
	}
}

func TestPathWithin(t *testing.T) {
	if !pathWithin("/media/usb", "/media/usb/immich-server-backup/library") {
		t.Fatal("expected nested path to be within base")
	}
	for _, target := range []string{"/media/usb", "/media/usb2/file", "/media/other", "/media/usb/.."} {
		if pathWithin("/media/usb", target) {
			t.Errorf("pathWithin(/media/usb, %q) = true, want false", target)
		}
	}
}

func TestFindLatestDBDump(t *testing.T) {
	backupsDir := t.TempDir()
	baseTime := time.Now().Add(-time.Hour)

	older := filepath.Join(backupsDir, "dump-older.sql.gz")
	newer := filepath.Join(backupsDir, "dump-newer.sql.gz")
	writeTestFile(t, older, "old")
	writeTestFile(t, newer, "new")
	if err := os.Chtimes(older, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, baseTime.Add(time.Minute), baseTime.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Hidden files and directories must not be selected.
	writeTestFile(t, filepath.Join(backupsDir, ".hidden.sql.gz"), "hidden")
	if err := os.Mkdir(filepath.Join(backupsDir, "nested"), 0755); err != nil {
		t.Fatal(err)
	}

	got, err := findLatestDBDump(backupsDir)
	if err != nil {
		t.Fatalf("findLatestDBDump returned error: %v", err)
	}
	if got != newer {
		t.Fatalf("findLatestDBDump = %q, want %q", got, newer)
	}

	// Equal modification times break ties deterministically by filename.
	tieTime := baseTime.Add(2 * time.Minute)
	tieA := filepath.Join(backupsDir, "dump-a.sql.gz")
	tieB := filepath.Join(backupsDir, "dump-b.sql.gz")
	writeTestFile(t, tieA, "a")
	writeTestFile(t, tieB, "b")
	for _, path := range []string{tieA, tieB} {
		if err := os.Chtimes(path, tieTime, tieTime); err != nil {
			t.Fatal(err)
		}
	}
	got, err = findLatestDBDump(backupsDir)
	if err != nil {
		t.Fatalf("findLatestDBDump tie returned error: %v", err)
	}
	if got != tieB {
		t.Fatalf("findLatestDBDump tie = %q, want %q", got, tieB)
	}
}

func TestFindLatestDBDumpErrors(t *testing.T) {
	if _, err := findLatestDBDump(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error for missing backup directory")
	}
	if _, err := findLatestDBDump(t.TempDir()); err == nil {
		t.Fatal("expected error for empty backup directory")
	}
}

func TestPreflightSources(t *testing.T) {
	paths, dumpPath := makeValidBackupPaths(t)

	got, err := preflightSources(paths)
	if err != nil {
		t.Fatalf("preflightSources returned error: %v", err)
	}
	if got != dumpPath {
		t.Fatalf("preflightSources dump = %q, want %q", got, dumpPath)
	}

	t.Run("missing library", func(t *testing.T) {
		paths, _ := makeValidBackupPaths(t)
		if err := os.RemoveAll(paths.libraryDir); err != nil {
			t.Fatal(err)
		}
		_, err := preflightSources(paths)
		if err == nil || !strings.Contains(err.Error(), "library source directory not found") || !strings.Contains(err.Error(), paths.libraryDir) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("missing config source", func(t *testing.T) {
		paths, _ := makeValidBackupPaths(t)
		if err := os.Remove(paths.envFile); err != nil {
			t.Fatal(err)
		}
		_, err := preflightSources(paths)
		if err == nil || !strings.Contains(err.Error(), ".env") || !strings.Contains(err.Error(), paths.envFile) {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("mixed up config source is directory", func(t *testing.T) {
		paths, _ := makeValidBackupPaths(t)
		if err := os.Remove(paths.composeFile); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(paths.composeFile, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := preflightSources(paths); err == nil {
			t.Fatal("expected error when config source is a directory")
		}
	})

	t.Run("missing exports directory", func(t *testing.T) {
		paths, _ := makeValidBackupPaths(t)
		if err := os.RemoveAll(paths.dbBackupsDir); err != nil {
			t.Fatal(err)
		}
		_, err := preflightSources(paths)
		if err == nil || !strings.Contains(err.Error(), "database backup directory not found") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestEstimateBackupSpace(t *testing.T) {
	paths, dumpPath := makeValidBackupPaths(t)
	writeTestFile(t, filepath.Join(paths.libraryDir, "a.jpg"), strings.Repeat("a", 100))
	writeTestFile(t, filepath.Join(paths.libraryDir, "nested", "b.jpg"), strings.Repeat("b", 200))
	writeTestFile(t, dumpPath, strings.Repeat("d", 50))
	target := t.TempDir()

	required, available, err := estimateBackupSpace(paths, dumpPath, target, false)
	if err != nil {
		t.Fatalf("estimateBackupSpace returned error: %v", err)
	}
	libraryBytes := int64(100 + 200)
	payloadBytes := int64(50 + len("{}")*2 + len("services: {}") + len("KEY=value") + len("{ }")*2)
	wantRequired := libraryBytes + payloadBytes + backupSpaceMarginBytes
	if required != wantRequired {
		t.Fatalf("required = %d, want %d", required, wantRequired)
	}
	if available <= 0 {
		t.Fatalf("available = %d, want positive", available)
	}

	parityRequired, _, err := estimateBackupSpace(paths, dumpPath, target, true)
	if err != nil {
		t.Fatalf("estimateBackupSpace with parity returned error: %v", err)
	}
	wantParityRequired := wantRequired + ((libraryBytes+payloadBytes)*parityRedundancyPercent+99)/100
	if parityRequired != wantParityRequired {
		t.Fatalf("parity required = %d, want %d", parityRequired, wantParityRequired)
	}

	t.Run("insufficient space", func(t *testing.T) {
		free, err := availableBytes(target)
		if err != nil {
			t.Fatal(err)
		}
		if free > (1 << 60) {
			t.Skip("filesystem free space too large for sparse file test")
		}
		hugePath := filepath.Join(paths.libraryDir, "huge.bin")
		huge, err := os.Create(hugePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := huge.Truncate(free + backupSpaceMarginBytes + 1); err != nil {
			huge.Close()
			t.Fatal(err)
		}
		if err := huge.Close(); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(hugePath)

		required, available, err := estimateBackupSpace(paths, dumpPath, target, false)
		if err == nil {
			t.Fatal("expected insufficient space error")
		}
		if available >= required {
			t.Fatalf("available %d should be below required %d", available, required)
		}
		if !strings.Contains(err.Error(), "insufficient free space") {
			t.Fatalf("error %q should mention insufficient free space", err)
		}
	})

	t.Run("missing target", func(t *testing.T) {
		_, _, err := estimateBackupSpace(paths, dumpPath, filepath.Join(t.TempDir(), "missing"), false)
		if err == nil {
			t.Fatal("expected error for missing target")
		}
	})
}

func TestValidateBackupFilesystem(t *testing.T) {
	for _, filesystem := range []string{"exfat", "NTFS", " ext4 "} {
		if err := validateBackupFilesystem(filesystem); err != nil {
			t.Errorf("validateBackupFilesystem(%q) returned error: %v", filesystem, err)
		}
	}
	for _, filesystem := range []string{"", "vfat", "iso9660", "zfs_member"} {
		err := validateBackupFilesystem(filesystem)
		if err == nil {
			t.Errorf("validateBackupFilesystem(%q) succeeded, want error", filesystem)
			continue
		}
		if !strings.Contains(err.Error(), "supported filesystems") {
			t.Errorf("validateBackupFilesystem(%q) error %q should list supported filesystems", filesystem, err)
		}
	}
}

func TestCheckMountWritable(t *testing.T) {
	if err := checkMountWritable(t.TempDir(), "ext4"); err != nil {
		t.Fatalf("checkMountWritable on writable temp dir returned error: %v", err)
	}
	if err := checkMountWritable(filepath.Join(t.TempDir(), "missing"), "ext4"); err == nil {
		t.Fatal("expected error for missing mount point")
	}
}

func TestReadOnlyFilesystemError(t *testing.T) {
	err := readOnlyFilesystemError("/media/usb", "apfs")
	if err == nil || !strings.Contains(err.Error(), "read-only") || !strings.Contains(err.Error(), "apfs") {
		t.Fatalf("unexpected read-only error: %v", err)
	}
}

func TestCheckWritableDir(t *testing.T) {
	dir := t.TempDir()
	if err := checkWritableDir(dir); err != nil {
		t.Fatalf("checkWritableDir returned error: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("write probe was not removed: %v", entries)
	}
	if err := checkWritableDir(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestWriteZipArchive(t *testing.T) {
	source := t.TempDir()
	writeTestFile(t, filepath.Join(source, "essential", "config.json"), `{"ok":true}`)
	writeTestFile(t, filepath.Join(source, "supplemental", ".env"), "KEY=value")
	if err := os.MkdirAll(filepath.Join(source, "empty"), 0755); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := writeZipArchive(&buf, source); err != nil {
		t.Fatalf("writeZipArchive returned error: %v", err)
	}

	reader, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	files := make(map[string]string)
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			files[file.Name] = "<dir>"
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", file.Name, err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", file.Name, err)
		}
		files[file.Name] = string(data)
	}

	if files["essential/config.json"] != `{"ok":true}` {
		t.Errorf("essential/config.json = %q", files["essential/config.json"])
	}
	if files["supplemental/.env"] != "KEY=value" {
		t.Errorf("supplemental/.env = %q", files["supplemental/.env"])
	}
	if files["empty/"] != "<dir>" {
		t.Errorf("empty/ = %q, want directory entry", files["empty/"])
	}
}

func TestBackupConfigs(t *testing.T) {
	paths, dumpPath := makeValidBackupPaths(t)
	_, err := preflightSources(paths)
	if err != nil {
		t.Fatalf("preflightSources returned error: %v", err)
	}
	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	service := NewBackupService()
	zipPath, err := service.backupConfigs(layout, paths, dumpPath)
	if err != nil {
		t.Fatalf("backupConfigs returned error: %v", err)
	}

	matches, err := filepath.Glob(filepath.Join(layout.configDir, "config-*.zip"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("found %d config zips, want 1: %v", len(matches), matches)
	}
	if zipPath != matches[0] {
		t.Fatalf("backupConfigs zipPath = %q, want %q", zipPath, matches[0])
	}
	name := filepath.Base(matches[0])
	suffix := strings.TrimPrefix(name, "config-")
	suffix = strings.TrimSuffix(suffix, ".zip")
	if _, err := time.Parse(configZipLayout, suffix); err != nil {
		t.Fatalf("zip name %q does not use timestamp layout: %v", name, err)
	}

	remaining, err := os.ReadDir(layout.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Fatalf("config directory has leftover files: %v", remaining)
	}

	reader, err := zip.OpenReader(matches[0])
	if err != nil {
		t.Fatalf("open config zip: %v", err)
	}
	defer reader.Close()
	entries := make(map[string]string)
	for _, file := range reader.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries[file.Name] = string(data)
	}

	wantContent := map[string]string{
		"essential/nixconfig.json":                 "{}",
		"essential/immich-config.json":             "{}",
		"essential/dump.sql.gz":                    "dump",
		"supplemental/docker-compose.yml":          "services: {}",
		"supplemental/.env":                        "KEY=value",
		"supplemental/nix-files/configuration.nix": "{ }",
		"supplemental/nix-files/immich.nix":        "{ }",
	}
	for path, want := range wantContent {
		if entries[path] != want {
			t.Errorf("zip entry %s = %q, want %q", path, entries[path], want)
		}
	}
	if readme := entries["readme.txt"]; !strings.Contains(readme, "restore-from-backups.md") {
		t.Errorf("readme.txt missing restore instructions link: %q", readme)
	}
	readme := entries["readme.txt"]
	for _, link := range []string{
		"https://github.com/smandable/ModernPAR",
		"https://github.com/Yutaka-Sawada/MultiPar",
		"http://quickpar.org.uk/",
		"https://github.com/Parchive/par2cmdline",
		"5% parity",
		"library/",
		"backup-parity.txt",
	} {
		if !strings.Contains(readme, link) {
			t.Errorf("readme.txt missing parity guidance %q", link)
		}
	}
}

func TestBackupLibraryMirrorsAndDeletes(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not available")
	}
	paths, _ := makeValidBackupPaths(t)
	writeTestFile(t, filepath.Join(paths.libraryDir, "a.jpg"), "a")
	writeTestFile(t, filepath.Join(paths.libraryDir, "nested", "b.jpg"), "b")

	layout, err := resolveBackupLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(layout.libraryDir, "stale.jpg"), "stale")

	service := NewBackupService()
	if err := service.backupLibrary(layout, paths, false); err != nil {
		t.Fatalf("backupLibrary returned error: %v", err)
	}

	if data, err := os.ReadFile(filepath.Join(layout.libraryDir, "a.jpg")); err != nil || string(data) != "a" {
		t.Fatalf("a.jpg = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(layout.libraryDir, "nested", "b.jpg")); err != nil || string(data) != "b" {
		t.Fatalf("nested/b.jpg = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(layout.libraryDir, "stale.jpg")); !os.IsNotExist(err) {
		t.Fatalf("stale.jpg should have been deleted by --delete: %v", err)
	}

	// Refuse a target outside the backup root before invoking rsync.
	outside := layout
	outside.libraryDir = filepath.Join(layout.mountPoint, "outside")
	if err := service.backupLibrary(outside, paths, false); err == nil || !strings.Contains(err.Error(), "outside backup root") {
		t.Fatalf("expected outside-root error, got %v", err)
	}
}

func TestBackupLibraryChecksumFlag(t *testing.T) {
	for _, verify := range []bool{false, true} {
		name := "without checksum"
		if verify {
			name = "with checksum"
		}
		t.Run(name, func(t *testing.T) {
			paths, _ := makeValidBackupPaths(t)
			writeTestFile(t, filepath.Join(paths.libraryDir, "a.jpg"), "a")
			layout, err := resolveBackupLayout(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			binDir := t.TempDir()
			logPath := filepath.Join(t.TempDir(), "rsync.args")
			t.Setenv("FAKE_RSYNC_LOG", logPath)
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_RSYNC_LOG\"\nexit 0\n"
			if err := os.WriteFile(filepath.Join(binDir, "rsync"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			service := NewBackupService()
			if err := service.backupLibrary(layout, paths, verify); err != nil {
				t.Fatalf("backupLibrary returned error: %v", err)
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read fake rsync args: %v", err)
			}
			hasChecksum := false
			for _, arg := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if arg == "--checksum" {
					hasChecksum = true
				}
			}
			if hasChecksum != verify {
				t.Fatalf("rsync args = %q, checksum present = %v, want %v", data, hasChecksum, verify)
			}
		})
	}
}

func TestBackupLibraryRejectsSymlinkedDestination(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not available")
	}
	paths, _ := makeValidBackupPaths(t)
	writeTestFile(t, filepath.Join(paths.libraryDir, "a.jpg"), "a")

	mount := t.TempDir()
	layout, err := resolveBackupLayout(mount)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(layout.root, 0755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, layout.libraryDir); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	service := NewBackupService()
	if err := service.backupLibrary(layout, paths, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("backupLibrary symlink error = %v", err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("library backup wrote outside backup root: %v", entries)
	}
}

func TestBackupConfigsRejectsSymlinkedConfigDir(t *testing.T) {
	paths, dumpPath := makeValidBackupPaths(t)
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

	service := NewBackupService()
	if _, err := service.backupConfigs(layout, paths, dumpPath); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("backupConfigs symlink error = %v", err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("config backup wrote outside backup root: %v", entries)
	}
}

func TestParseRsyncProgress(t *testing.T) {
	progress := parseRsyncProgress("    123,456,789  45%  123.45MB/s    0:12:34 (xfr#123, to-chk=456/789)")
	if !progress.HasPercent || progress.Percent != 45 {
		t.Fatalf("percent = %d (has=%v), want 45", progress.Percent, progress.HasPercent)
	}
	if !progress.HasFileCounts || progress.Processed != 333 || progress.Total != 789 {
		t.Fatalf("files = %d/%d (has=%v), want 333/789", progress.Processed, progress.Total, progress.HasFileCounts)
	}

	malformed := parseRsyncProgress("rsync: something weird happened")
	if malformed.HasPercent || malformed.HasFileCounts {
		t.Fatalf("malformed line produced progress: %+v", malformed)
	}
}

func TestApplyRsyncProgress(t *testing.T) {
	service := NewBackupService()
	service.applyRsyncProgress(parseRsyncProgress("  0  45%  1MB/s  0:00:01 (xfr#1, to-chk=456/789)"))
	state := service.GetState()
	if state.ProgressPercent != 48 {
		t.Fatalf("ProgressPercent = %d, want 48", state.ProgressPercent)
	}
	if state.ProcessedFiles != 333 || state.TotalFiles != 789 {
		t.Fatalf("files = %d/%d, want 333/789", state.ProcessedFiles, state.TotalFiles)
	}

	service.applyRsyncProgress(parseRsyncProgress("  0 100%  1MB/s  0:00:01 (xfr#1, to-chk=0/1)"))
	state = service.GetState()
	if state.ProgressPercent != 95 {
		t.Fatalf("ProgressPercent = %d, want 95", state.ProgressPercent)
	}
	if state.ProcessedFiles != 1 || state.TotalFiles != 1 {
		t.Fatalf("files = %d/%d, want 1/1", state.ProcessedFiles, state.TotalFiles)
	}
}

func TestSplitRsyncOutput(t *testing.T) {
	scanner := bufio.NewScanner(strings.NewReader("line1\rline2\nline3\r\n"))
	scanner.Split(splitRsyncOutput)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"line1", "line2", "line3", ""}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("lines = %q, want %q", lines, want)
		}
	}
}

func TestBackupHistorySaveAndLoad(t *testing.T) {
	historyPath := filepath.Join(t.TempDir(), "backup-history.json")
	entry := BackupHistoryEntry{
		Timestamp:       time.Now(),
		Status:          "success",
		DiskUsed:        "sda1",
		ParityRequested: true,
		ParityStatus:    parityStatusSuccess,
	}

	if err := saveBackupHistoryTo(historyPath, &BackupHistory{Backups: []BackupHistoryEntry{entry}}); err != nil {
		t.Fatalf("saveBackupHistoryTo returned error: %v", err)
	}

	entries, err := os.ReadDir(filepath.Dir(historyPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "backup-history.json" {
		t.Fatalf("unexpected files after atomic save: %v", entries)
	}
	info, err := os.Stat(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("history permissions = %o, want 0600", info.Mode().Perm())
	}

	loaded, err := loadBackupHistoryFrom(historyPath)
	if err != nil {
		t.Fatalf("loadBackupHistoryFrom returned error: %v", err)
	}
	if len(loaded.Backups) != 1 || loaded.Backups[0].DiskUsed != "sda1" {
		t.Fatalf("loaded history = %+v", loaded.Backups)
	}
	if !loaded.Backups[0].ParityRequested || loaded.Backups[0].ParityStatus != parityStatusSuccess {
		t.Fatalf("loaded parity fields = %+v", loaded.Backups[0])
	}
}

func TestBackupHistoryPrunesEntries(t *testing.T) {
	historyPath := filepath.Join(t.TempDir(), "backup-history.json")
	history := &BackupHistory{}
	for i := 0; i < maxBackupHistoryEntries+5; i++ {
		history.Backups = append(history.Backups, BackupHistoryEntry{
			Timestamp: time.Now(),
			Status:    "success",
			DiskUsed:  string(rune('a' + i%26)),
		})
	}
	history.Backups[0].DiskUsed = "first"
	history.Backups[len(history.Backups)-1].DiskUsed = "last"

	if err := saveBackupHistoryTo(historyPath, history); err != nil {
		t.Fatalf("saveBackupHistoryTo returned error: %v", err)
	}
	loaded, err := loadBackupHistoryFrom(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Backups) != maxBackupHistoryEntries {
		t.Fatalf("len(Backups) = %d, want %d", len(loaded.Backups), maxBackupHistoryEntries)
	}
	if loaded.Backups[len(loaded.Backups)-1].DiskUsed != "last" {
		t.Fatal("last entry was not preserved")
	}
	if loaded.Backups[0].DiskUsed == "first" {
		t.Fatal("oldest entry should have been pruned")
	}
}

func TestBeginBackupForcesChecksumWhenParityRequested(t *testing.T) {
	tests := []struct {
		name       string
		verify     bool
		parity     bool
		wantVerify bool
	}{
		{name: "defaults", verify: false, parity: false, wantVerify: false},
		{name: "verify only", verify: true, parity: false, wantVerify: true},
		{name: "parity forces checksum", verify: false, parity: true, wantVerify: true},
		{name: "both enabled", verify: true, parity: true, wantVerify: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			service := NewBackupService()
			run, err := service.beginBackup(tc.verify, tc.parity)
			if err != nil {
				t.Fatalf("beginBackup returned error: %v", err)
			}
			if run.verifyChecksum != tc.wantVerify {
				t.Fatalf("run.verifyChecksum = %v, want %v", run.verifyChecksum, tc.wantVerify)
			}
			state := service.GetState()
			if state.VerifyChecksum != tc.wantVerify {
				t.Fatalf("state.VerifyChecksum = %v, want %v", state.VerifyChecksum, tc.wantVerify)
			}
			if state.ParityRequested != tc.parity {
				t.Fatalf("state.ParityRequested = %v, want %v", state.ParityRequested, tc.parity)
			}
		})
	}
}

func TestBackupRunIsSingleFlight(t *testing.T) {
	service := NewBackupService()
	run, err := service.beginBackup(true, true)
	if err != nil {
		t.Fatalf("beginBackup returned error: %v", err)
	}
	if _, err := service.beginBackup(false, false); !errors.Is(err, ErrBackupInProgress) {
		t.Fatalf("second beginBackup error = %v, want ErrBackupInProgress", err)
	}
	state := service.GetState()
	if !state.InProgress || state.Status != "starting" || !state.ParityRequested || state.ParityStatus != parityStatusNotRun {
		t.Fatalf("claimed state = %+v", state)
	}

	service.setComplete(100, "Backup completed successfully")
	if service.GetState().InProgress {
		t.Fatal("complete state still reports InProgress")
	}
	if _, err := service.beginBackup(false, false); err != nil {
		t.Fatalf("beginBackup after completion returned error: %v", err)
	}

	// The old completion timer must not wipe a newer backup's state.
	service.resetStateIfComplete(run.startTime)
	state = service.GetState()
	if !state.InProgress {
		t.Fatal("resetStateIfComplete cleared a newer backup")
	}
}

func TestCompleteStatePreservesParityWarning(t *testing.T) {
	service := NewBackupService()
	service.state = BackupState{
		InProgress:      true,
		Status:          "parity",
		ParityRequested: true,
		ParityStatus:    parityStatusFailed,
		ParityError:     "par2 create failed",
		StartTime:       time.Now(),
	}
	service.setComplete(100, "Backup completed (parity generation failed; backup files intact)")
	state := service.GetState()
	if state.InProgress || state.Status != "complete" {
		t.Fatalf("complete state = %+v", state)
	}
	if !state.ParityRequested || state.ParityStatus != parityStatusFailed || state.ParityError != "par2 create failed" {
		t.Fatalf("parity fields lost: %+v", state)
	}
}

func TestBackupHistoryMissingAndCorrupt(t *testing.T) {
	t.Run("missing file returns empty history", func(t *testing.T) {
		history, err := loadBackupHistoryFrom(filepath.Join(t.TempDir(), "missing.json"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if history.Backups == nil || len(history.Backups) != 0 {
			t.Fatalf("history = %+v, want empty non-nil slice", history.Backups)
		}
	})

	t.Run("corrupt file is preserved and reset", func(t *testing.T) {
		dir := t.TempDir()
		historyPath := filepath.Join(dir, "backup-history.json")
		corruptContent := "{not json"
		writeTestFile(t, historyPath, corruptContent)

		history, err := loadBackupHistoryFrom(historyPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if history.Backups == nil || len(history.Backups) != 0 {
			t.Fatalf("history = %+v, want empty non-nil slice", history.Backups)
		}
		if _, err := os.Stat(historyPath); !os.IsNotExist(err) {
			t.Fatalf("corrupt history file still exists at original path: %v", err)
		}
		preserved, err := filepath.Glob(historyPath + ".corrupt-*")
		if err != nil {
			t.Fatal(err)
		}
		if len(preserved) != 1 {
			t.Fatalf("preserved corrupt files = %v, want 1", preserved)
		}
		data, err := os.ReadFile(preserved[0])
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != corruptContent {
			t.Fatalf("preserved content = %q, want %q", data, corruptContent)
		}
	})
}
