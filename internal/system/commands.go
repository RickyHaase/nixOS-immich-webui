package system

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
)

// ApplyChanges runs nixos-rebuild switch to apply configuration changes
func ApplyChanges() error {
	slog.Debug("applyChanges()")
	cmd := exec.Command("nixos-rebuild", "switch")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	if err != nil {
		slog.Debug("| error running 'nixos-rebuild switch' |", "err", err)
		return fmt.Errorf("failed to execute nixos-rebuild: %w", err)
	}

	slog.Info("NixOS rebuild completed successfully.")
	return nil
}

// RollbackConfigJSON restores the previous configuration from .old backup
// This function is called when nixos-rebuild fails to restore a working state
func RollbackConfigJSON() error {
	slog.Info("| Rolling back configuration to previous version |")

	configPath := config.NixDir + config.NixConfigFile
	backupPath := config.NixDir + config.NixConfigFile + ".old"

	// Check if backup exists
	if _, err := os.Stat(backupPath); os.IsNotExist(err) {
		slog.Error("| No backup configuration found for rollback |", "path", backupPath)
		return fmt.Errorf("no backup configuration found at %s", backupPath)
	}

	// Restore from backup using atomic rename
	if err := os.Rename(backupPath, configPath); err != nil {
		slog.Error("| Failed to restore backup configuration |", "err", err)
		return fmt.Errorf("failed to restore backup: %w", err)
	}

	slog.Info("| Configuration successfully rolled back to previous version |")
	return nil
}

// GetStatus returns the status of immich-app.service
func GetStatus() string {
	slog.Debug("getStatus()")
	cmd := exec.Command("systemctl", "show", "-p", "ActiveState", "--value", "immich-app.service")
	output, err := cmd.Output()
	if err != nil {
		slog.Error("| Error getting status of immich-app.service |", "err", err)
		return "Error getting status"
	}

	status := string(output)
	switch status {
	case "active\n":
		return "Running"
	case "inactive\n":
		return "Stopped"
	default:
		slog.Error("| Unexpected status of immich-app.service |", "err", err)
		return "Unknown state"
	}
}

// ImmichService controls the immich-app.service (start, stop, etc.)
func ImmichService(command string) error {
	slog.Debug("immichService(string)", "string", command)
	cmd := exec.Command("systemctl", command, "immich-app.service")
	err := cmd.Run()
	if err != nil {
		slog.Error("Error running %s against immich-app.service: %v", command, err)
		return err
	}
	return nil
}

// UpdateImmichContainer pulls new Immich container images
func UpdateImmichContainer() error {
	slog.Debug("updateImmichContainer()")
	path := config.ImmichDir + "docker-compose.yml"
	cmd := exec.Command("docker", "compose", "-f", path, "pull")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	fmt.Println(cmd)
	err := cmd.Run()
	if err != nil {
		slog.Debug("| Error executing 'docker compose pull' |", "cmd", cmd, "err", err)
		return fmt.Errorf("failed to pull new containers: %w", err)
	}

	slog.Info("compose pull completed successfully")
	return nil
}

// GetEligibleDisks returns USB partitions with a supported backup filesystem.
func GetEligibleDisks() ([]config.EligibleDisk, error) {
	eligibleDisks := []config.EligibleDisk{}

	cmd := exec.Command("lsblk", "-J", "-o", "NAME,SIZE,FSTYPE,TRAN,MODEL,LABEL")
	out, err := cmd.Output()
	if err != nil {
		slog.Error("Error running lsblk:", "err", err)
		return eligibleDisks, err
	}

	var lsblkData config.LSBLKOutput
	if err := json.Unmarshal(out, &lsblkData); err != nil {
		slog.Error("Error parsing JSON:", "err", err)
		return eligibleDisks, err
	}

	return eligibleDisksFromLSBLK(lsblkData), nil
}

func eligibleDisksFromLSBLK(lsblkData config.LSBLKOutput) []config.EligibleDisk {
	eligibleDisks := []config.EligibleDisk{}

	// Only USB-attached partitions whose filesystem is on the backup allowlist
	// are offered. Writability is verified later during backup preflight.
	for _, device := range lsblkData.BlockDevices {
		if device.Transport != "usb" {
			continue
		}
		for _, part := range device.Children {
			if !config.IsSupportedBackupFilesystem(part.FSType) {
				continue
			}
			slog.Debug("Eligible Block Drive Found", "Partition Name", part.Label, "Partition Size", part.Size, "Filesystem", part.FSType, "Device Model", device.Model, "Device Name", part.Name)
			eligibleDisks = append(eligibleDisks, config.EligibleDisk{
				PartitionLabel: part.Label,
				PartitionSize:  part.Size,
				Model:          device.Model,
				Identifier:     part.Name,
				Filesystem:     part.FSType,
			})
		}
	}

	return eligibleDisks
}

// PowerOff executes system poweroff command
func PowerOff() error {
	slog.Info("Received Poweroff Request")

	cmd := exec.Command("poweroff")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	if err != nil {
		slog.Error("| Error executing poweroff |", "err", err)
		return fmt.Errorf("failed to execute poweroff: %w", err)
	}
	return nil
}

// Reboot executes system reboot command
func Reboot() error {
	slog.Info("Received Reboot Request")

	cmd := exec.Command("reboot")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	if err != nil {
		slog.Error("| Error executing reboot |", "err", err)
		return fmt.Errorf("failed to execute reboot: %w", err)
	}
	return nil
}
