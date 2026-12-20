package handlers

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html"
	htmltemplate "html/template"
	"io"
	"log/slog"
	"net/http"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
	"github.com/RickyHaase/nixOS-immich-webui/internal/services"
	"github.com/RickyHaase/nixOS-immich-webui/internal/system"
)

// BackupHandler handles backup operations
type BackupHandler struct {
	templates     embed.FS
	backupService *services.BackupService
}

// NewBackupHandler creates a new backup handler
func NewBackupHandler(templates embed.FS, backupService *services.BackupService) *BackupHandler {
	return &BackupHandler{
		templates:     templates,
		backupService: backupService,
	}
}

// HandleGetDisks returns eligible disks for backup
func (h *BackupHandler) HandleGetDisks(w http.ResponseWriter, r *http.Request) {
	disks, err := system.GetEligibleDisks()
	if err != nil {
		slog.Error("Error getting eligible disks", "err", err)
	}

	if len(disks) == 0 {
		slog.Debug("No eligible disks found")
		tmpl, err := htmltemplate.ParseFS(h.templates, "web/no_disks.html")
		if err != nil {
			slog.Error("| Error parsing no disks template |", "err", err)
			http.Error(w, "Failed to render disk list", http.StatusInternalServerError)
			return
		}

		data := struct {
			SupportedFilesystems string
		}{
			SupportedFilesystems: config.SupportedBackupFilesystemsLabel(),
		}
		if err := tmpl.ExecuteTemplate(w, "no_disks", data); err != nil {
			slog.Error("| Error executing no disks template |", "err", err)
			http.Error(w, "Failed to render disk list", http.StatusInternalServerError)
			return
		}
		return
	}

	tmpl, err := htmltemplate.ParseFS(h.templates, "web/disk_options.html")
	if err != nil {
		slog.Error("| Error parsing disk options template |", "err", err)
		http.Error(w, "Failed to render disk list", http.StatusInternalServerError)
		return
	}

	if err := tmpl.ExecuteTemplate(w, "disk_options", disks); err != nil {
		slog.Error("| Error executing disk options template |", "err", err)
		http.Error(w, "Failed to render disk list", http.StatusInternalServerError)
		return
	}
}

// writeBackupError renders validation errors inline for HTMX requests (which
// do not swap non-2xx responses by default) and as plain text otherwise.
func writeBackupError(w http.ResponseWriter, r *http.Request, status int, message string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `<div style="padding: 10px; background: #f8d7da; color: #721c24; border: 1px solid #f5c6cb; border-radius: 4px; margin: 10px 0;"><strong>Backup request failed:</strong> %s</div>`, html.EscapeString(message))
		return
	}
	http.Error(w, message, status)
}

// HandleBackup processes backup requests (starts backup in background)
func (h *BackupHandler) HandleBackup(w http.ResponseWriter, r *http.Request) {
	slog.Info("Received Backup Request")

	err := r.ParseForm()
	if err != nil {
		slog.Error("| Error parsing backup form submission |", "err", err)
		writeBackupError(w, r, http.StatusBadRequest, "Failed to parse form data")
		return
	}

	selectedDisk := r.FormValue("select-disk")
	verifyChecksum := r.FormValue("verify-backup") == "true"
	includeParity := r.FormValue("include-parity") == "true"
	slog.Debug("Selected disk", "disk", selectedDisk, "verify", verifyChecksum || includeParity, "verifyRequested", verifyChecksum, "parity", includeParity)

	// Validate disk selection
	disks, err := system.GetEligibleDisks()
	if err != nil {
		slog.Error("| Error getting eligible disks |", "err", err)
		writeBackupError(w, r, http.StatusInternalServerError, "Error getting eligible disks")
		return
	}

	matchFound := false
	for _, disk := range disks {
		if disk.Identifier == selectedDisk {
			matchFound = true
			break
		}
	}

	if !matchFound {
		slog.Error("| Invalid disk selection |", "selectedDisk", selectedDisk)
		writeBackupError(w, r, http.StatusBadRequest, "Disk is not available for backups. Select a USB partition with a supported writable filesystem (exFAT recommended) and refresh the list.")
		return
	}

	if err := h.backupService.StartBackup(selectedDisk, verifyChecksum, includeParity); err != nil {
		if errors.Is(err, services.ErrBackupInProgress) {
			slog.Warn("| Backup already in progress |")
			writeBackupError(w, r, http.StatusConflict, "A backup is already in progress. Please wait for it to complete.")
			return
		}
		slog.Error("| Error starting backup |", "err", err)
		writeBackupError(w, r, http.StatusInternalServerError, "Failed to start backup.")
		return
	}

	// Non-JS form submissions land on the status page and auto-refresh there.
	if r.Header.Get("HX-Request") != "true" {
		http.Redirect(w, r, "/backupstatus", http.StatusSeeOther)
		return
	}

	// Return immediately with "backup started" message that triggers status polling
	htmlResponse := `<div style="padding: 10px; background: #d4edda; color: #155724; border: 1px solid #c3e6cb; border-radius: 4px; margin: 10px 0;"
	                      hx-get="/backupstatus" hx-trigger="load delay:500ms" hx-target="#backup-status" hx-swap="innerHTML">
		<strong>Backup Started!</strong><br>
		The backup is now running in the background. Progress will be shown below.
	</div>`

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(htmlResponse))
}

// HandleGetBackupStatus returns backup status information with current state
func (h *BackupHandler) HandleGetBackupStatus(w http.ResponseWriter, r *http.Request) {
	// Get current backup state
	state := h.backupService.GetState()

	// Get last backup from history
	lastBackup, err := services.GetLastBackup()
	if err != nil {
		slog.Error("| Error getting last backup |", "err", err)
		// Continue anyway, just won't show last backup info
	}

	// Prepare template data
	data := struct {
		State      services.BackupState
		LastBackup *services.BackupHistoryEntry
	}{
		State:      state,
		LastBackup: lastBackup,
	}

	tmpl, err := htmltemplate.ParseFS(h.templates, "web/backup_status.html")
	if err != nil {
		slog.Error("| Error parsing backup status template |", "err", err)
		http.Error(w, "Failed to render backup status", http.StatusInternalServerError)
		return
	}

	var fragment bytes.Buffer
	if err := tmpl.Execute(&fragment, data); err != nil {
		slog.Error("| Error executing backup status template |", "err", err)
		http.Error(w, "Failed to render backup status", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Header.Get("HX-Request") == "true" {
		w.Write(fragment.Bytes())
		return
	}

	// Non-JS fallback: full page that refreshes while a backup is active.
	if state.InProgress || state.Status == "complete" {
		w.Header().Set("Refresh", "2")
	}
	io.WriteString(w, `<!DOCTYPE html><html lang="en"><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1.0"><title>Backup Status</title></head><body>`)
	w.Write(fragment.Bytes())
	io.WriteString(w, `<p><a href="/">Back to main</a></p></body></html>`)
}
