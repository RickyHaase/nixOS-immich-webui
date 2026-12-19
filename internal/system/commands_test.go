package system

import (
	"testing"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
)

func TestSupportedBackupFilesystems(t *testing.T) {
	for _, filesystem := range []string{"exfat", "NTFS", " ext4 ", "ext3", "ext2", "xfs", "btrfs", "hfsplus", "apfs"} {
		if !config.IsSupportedBackupFilesystem(filesystem) {
			t.Errorf("IsSupportedBackupFilesystem(%q) = false, want true", filesystem)
		}
	}
	for _, filesystem := range []string{"", "vfat", "iso9660", "zfs_member", "crypto_LUKS"} {
		if config.IsSupportedBackupFilesystem(filesystem) {
			t.Errorf("IsSupportedBackupFilesystem(%q) = true, want false", filesystem)
		}
	}
}

func TestEligibleDisksFromLSBLK(t *testing.T) {
	data := config.LSBLKOutput{BlockDevices: []config.BlockDevice{
		{
			Name:      "sda",
			Model:     "USB Disk",
			Transport: "usb",
			Children: []config.BlockDevice{
				{Name: "sda1", Size: "64G", FSType: "exfat", Label: "Backup"},
				{Name: "sda2", Size: "128G", FSType: "ntfs", Label: "Photos"},
				{Name: "sda3", Size: "32G", FSType: "vfat", Label: "EFI"},
				{Name: "sda4", Size: "16G", FSType: "iso9660"},
			},
		},
		{
			Name:      "sdb",
			Model:     "Internal Disk",
			Transport: "sata",
			Children: []config.BlockDevice{
				{Name: "sdb1", Size: "512G", FSType: "ext4", Label: "Internal"},
			},
		},
		{
			Name:      "sdc",
			Model:     "Mac Disk",
			Transport: "usb",
			Children: []config.BlockDevice{
				{Name: "sdc2", Size: "500G", FSType: "apfs", Label: "MacBackup"},
			},
		},
	}}

	disks := eligibleDisksFromLSBLK(data)
	if len(disks) != 3 {
		t.Fatalf("eligibleDisksFromLSBLK returned %d disks, want 3: %+v", len(disks), disks)
	}

	want := []config.EligibleDisk{
		{PartitionLabel: "Backup", PartitionSize: "64G", Model: "USB Disk", Identifier: "sda1", Filesystem: "exfat"},
		{PartitionLabel: "Photos", PartitionSize: "128G", Model: "USB Disk", Identifier: "sda2", Filesystem: "ntfs"},
		{PartitionLabel: "MacBackup", PartitionSize: "500G", Model: "Mac Disk", Identifier: "sdc2", Filesystem: "apfs"},
	}
	for i, disk := range disks {
		if disk != want[i] {
			t.Errorf("disk[%d] = %+v, want %+v", i, disk, want[i])
		}
	}
}
