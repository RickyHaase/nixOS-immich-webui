package handlers

import (
	"bytes"
	htmltemplate "html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
	"github.com/RickyHaase/nixOS-immich-webui/internal/services"
	"github.com/RickyHaase/nixOS-immich-webui/internal/templates"
)

func TestWriteBackupError(t *testing.T) {
	t.Run("htmx returns inline escaped fragment", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/backup", nil)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		writeBackupError(rec, req, http.StatusConflict, "already <running>")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 for HTMX-swapped error", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Backup request failed") || !strings.Contains(body, "already &lt;running&gt;") {
			t.Fatalf("unexpected HTMX error body: %q", body)
		}
	})

	t.Run("non-htmx keeps HTTP status", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/backup", nil)
		rec := httptest.NewRecorder()
		writeBackupError(rec, req, http.StatusConflict, "already running")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "already running") {
			t.Fatalf("unexpected plain error body: %q", rec.Body.String())
		}
	})
}

func TestBackupStatusCompleteParityWarningRendering(t *testing.T) {
	tmpl, err := htmltemplate.ParseFS(templates.FS, "web/backup_status.html")
	if err != nil {
		t.Fatal(err)
	}
	data := struct {
		State      services.BackupState
		LastBackup *services.BackupHistoryEntry
	}{
		State: services.BackupState{
			InProgress:      false,
			Status:          "complete",
			ParityRequested: true,
			ParityStatus:    "failed",
			ParityError:     "par2 create failed",
		},
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.Contains(body, "Parity data was not generated") ||
		!strings.Contains(body, "Your backup files are intact") ||
		!strings.Contains(body, "par2 create failed") {
		t.Fatalf("complete parity warning missing from status fragment: %s", body)
	}
	if !strings.Contains(body, `hx-trigger="after 3s"`) {
		t.Fatalf("complete status should schedule an idle refresh: %s", body)
	}
}

func TestBackupStatusCompleteParitySuccessRendering(t *testing.T) {
	tmpl, err := htmltemplate.ParseFS(templates.FS, "web/backup_status.html")
	if err != nil {
		t.Fatal(err)
	}
	data := struct {
		State      services.BackupState
		LastBackup *services.BackupHistoryEntry
	}{
		State: services.BackupState{
			Status:          "complete",
			ParityRequested: true,
			ParityStatus:    "success",
		},
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.Contains(body, "✓ 5% PAR2 recovery files generated for the library and config/database archive.") {
		t.Fatalf("complete parity success message missing full-snapshot scope: %s", body)
	}
}

func TestBackupStatusHistoryParityLabelStaysGeneric(t *testing.T) {
	tmpl, err := htmltemplate.ParseFS(templates.FS, "web/backup_status.html")
	if err != nil {
		t.Fatal(err)
	}
	data := struct {
		State      services.BackupState
		LastBackup *services.BackupHistoryEntry
	}{
		State: services.BackupState{Status: "idle"},
		LastBackup: &services.BackupHistoryEntry{
			Status:          "success",
			ParityRequested: true,
			ParityStatus:    "success",
		},
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.Contains(body, "✓ generated") {
		t.Fatalf("history parity success label missing: %s", body)
	}
	if strings.Contains(body, "5%") || strings.Contains(body, "10%") {
		t.Fatalf("history parity label must not claim a redundancy level for older entries: %s", body)
	}
}

func TestRootPageRendersBackupFormWithoutJS(t *testing.T) {
	tmpl, err := htmltemplate.ParseFS(templates.FS, "web/index.html", "web/oauth_form.html", "web/disk_options.html", "web/no_disks.html")
	if err != nil {
		t.Fatal(err)
	}

	data := rootPageData{
		NixConfig: &config.NixConfig{},
		Disks: []config.EligibleDisk{{
			PartitionLabel: "Backup",
			PartitionSize:  "64G",
			Model:          "USB Disk",
			Identifier:     "sda1",
			Filesystem:     "exfat",
		}},
		SupportedFilesystems: "TEST_FS_LIST",
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	for _, want := range []string{
		`<form id="backup-form" method="post" action="/backup">`,
		`<option value="sda1">Backup (64G, exfat) on USB Disk</option>`,
		`name="include-parity"`,
		`Include parity data (5% PAR2) for the backed-up library and config/database archive`,
		`Selecting parity automatically enables checksum verification`,
		`(TEST_FS_LIST)`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("root page missing %q", want)
		}
	}

	data.Disks = nil
	buf.Reset()
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "No eligible USB disks found. Supported filesystems: TEST_FS_LIST") {
		t.Fatalf("root page without disks missing actionable fallback: %s", buf.String())
	}
}

func TestBackupStatusFullPageFallback(t *testing.T) {
	handler := NewBackupHandler(templates.FS, services.NewBackupService())

	// Non-HTMX GET renders a complete HTML page with a back link.
	req := httptest.NewRequest(http.MethodGet, "/backupstatus", nil)
	rec := httptest.NewRecorder()
	handler.HandleGetBackupStatus(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "<!DOCTYPE html>") || !strings.Contains(body, `href="/"`) {
		t.Fatalf("non-HTMX status is not a full page: %q", body)
	}

	// HTMX GET returns only the fragment.
	req = httptest.NewRequest(http.MethodGet, "/backupstatus", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	handler.HandleGetBackupStatus(rec, req)
	body = rec.Body.String()
	if strings.Contains(body, "<!DOCTYPE html>") || strings.Contains(body, `href="/"`) {
		t.Fatalf("HTMX status should be fragment-only: %q", body)
	}
}
