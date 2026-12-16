# Deployment Guide

This guide walks you through the complete setup process for the NixOS Immich WebUI system, from initial hardware setup to a fully functional photo backup server.

## Prerequisites

### Hardware Requirements
- Separate boot and storage drives recommended
  - Boot drive: SSD (minimum 32GB, recommended will be as big as you can afford up to the size of the library once I have the internal backups feature working)
  - Storage drive: HDD or SSD for photos and database (ZFS supports multi-disk pooling if you have multiple disks you want to use for redundancy and error correction)
- Minimum system requirements meeting both NixOS and [Immich](https://immich.app/docs/install/requirements/#hardware) specifications
- Network connectivity during installation

### Before You Begin
- Ensure your system meets the hardware requirements
- Have a USB drive ready for NixOS installation
- Know your target hostname (default: `immich`)

## Installation Overview

The deployment process follows these main steps:
1. **System Setup**: Install NixOS with basic configuration
2. **Storage Setup**: Configure ZFS pool for data storage
3. **NixOS Configuration**: Install modular configuration files
4. **Immich Setup**: Configure Docker containers and services
5. **WebUI Deployment**: Install and run the management interface

## Step 1: System Setup

Follow the [System Setup Guide](system.md) to:
- Configure BIOS settings
- Install NixOS with appropriate partitioning
- Complete initial system configuration

**Important**: Choose "No desktop" during installation unless you need GUI access.

## Step 2: Storage Setup

Follow the [Storage Setup Guide](storage.md) to:
- Configure ZFS support in NixOS
- Create the `tank` ZFS pool
- Set up required datasets for Immich and PostgreSQL

After completing storage setup, verify your datasets:
```bash
zfs list
# Should include: tank, tank/pgdata, tank/immich, tank/immich/library,
# tank/config-backups, and tank/immich-compose
```

## Step 3: NixOS Configuration

### Copy Configuration Files

Copy the modular NixOS configuration files to your system:

```bash
# Download the repository examples to /tmp (no Git installation is required)
curl -fsSL https://github.com/RickyHaase/nixOS-immich-webui/archive/refs/heads/main.tar.gz \
  | tar -xzf - -C /tmp

# Keep modules in a subdirectory: NixOS 26.05 can treat /etc/nixos/system.nix
# as a system configuration rather than as an imported module.
sudo mkdir -p /etc/nixos/modules
sudo cp -r /tmp/nixOS-immich-webui-main/example/etc/nixos/. /etc/nixos/modules/

# The WebUI reads /etc/nixos/nixconfig.json; Nix modules read it relative to
# their directory. Use a symlink so both paths always refer to the same file.
sudo cp /etc/nixos/modules/nixconfig.json /etc/nixos/nixconfig.json
sudo ln -sfn ../nixconfig.json /etc/nixos/modules/nixconfig.json
```

These commands place the NixOS modules under `/etc/nixos/modules` and make the JSON settings available both to Nix and to the WebUI. Keep the extracted directory until you finish Step 4.

### Update configuration.nix

Edit `/etc/nixos/configuration.nix` to add the required imports. Add these lines to the `imports` section:

```nix
{
  imports = [
    ./hardware-configuration.nix

    # Add these modules:
    ./modules/system.nix
    ./modules/zfs.nix
    ./modules/admin.nix
    ./modules/networking.nix
    ./modules/immich.nix
    # ./modules/remoteaccess.nix  # Uncomment later if needed
  ];

}
```

Comment out the default hostname

```nix
  # networking.hostName = "nixos";
```

### Configure JSON Settings

Edit `/etc/nixos/nixconfig.json` to customize your installation:

```json
{
  "system": {
    "timeZone": "America/New_York",
    "autoUpgrade": false,
    "upgradeTime": "02:00",
    "upgradeLower": "02:30",
    "upgradeUpper": "03:00"
  },
  "remoteAccess": {
    "tailscale": {
      "enable": false,
      "authKey": ""
    },
    "cloudflared": {
      "enable": false,
      "token": ""
    }
  }
}
```

This must be valid JSON (do not add comments). Leave remote access disabled until you have configured the corresponding credentials.

Additionally, edit the hostname in `/etc/nixos/networking.nix`:

```nix
let
  hostName = "immich";  # Change this to your desired hostname
in
```

> **Service start order**
>
> Complete Steps 4 and 5 before rebuilding. The example `system.nix` enables a service that expects the WebUI binary at `/root/nixmich-prod/nixmich`; switching before installing that binary will leave the service failing.

## Step 4: Immich Setup

After creating and mounting the ZFS datasets, copy the example files into the paths expected by `immich.nix` and the Compose file:

```bash
sudo cp /tmp/nixOS-immich-webui-main/example/tank/immich-compose/docker-compose.yml /tank/immich-compose/
sudo cp /tmp/nixOS-immich-webui-main/example/tank/immich-compose/example.env /tank/immich-compose/.env
sudo cp /tmp/nixOS-immich-webui-main/example/tank/immich/immich-config.json /tank/immich/immich-config.json
sudo chmod 600 /tank/immich-compose/.env
```

Edit `/tank/immich-compose/.env` and replace its example database password with a unique, strong value before starting Immich. Keep this file private; it contains credentials. The example values point the Compose volume at `/tank/immich` and the database at `/tank/pgdata`; keep them consistent with the dataset layout and `IMMICH_CONFIG_FILE` setting.

## Step 5: WebUI Deployment

Build the production binary on the development station, then copy and install it on the target server:

```bash
CGO_ENABLED=0 go build -o nixmich .
TEST_VM=your-test-vm-hostname-or-IP
ssh "labadmin@$TEST_VM" 'hostname'
scp nixmich "labadmin@$TEST_VM:/tmp/nixmich"

ssh -t "labadmin@$TEST_VM" \
  'sudo install -D -o root -g root -m 0755 /tmp/nixmich /root/nixmich-prod/nixmich'
```

The `nixmich` systemd service is declared in `example/etc/nixos/system.nix`; it runs as root from `/root/nixmich-prod/nixmich`. The example `networking.nix` configures Caddy to proxy the UI on port `8080`.

### Validate and activate the configuration

```bash
sudo nixos-rebuild test
sudo nixos-rebuild switch
systemctl status immich-app nixmich
journalctl -u nixmich -n 50 --no-pager
```

The example NixOS modules define both `immich-app` and `nixmich` systemd services.

## Step 6: First Access and Configuration

### Access the Services

Once everything is running, you can access:

- **Immich**: `http://immich.local` (or `http://your-hostname.local`)
- **WebUI Admin**: `http://immich.local:8080` (or `http://your-hostname.local:8080`)

### Initial Immich Setup

1. Open `http://immich.local` in your browser
2. Create your admin account
3. Configure your library settings
4. Start uploading photos

### Initial WebUI Configuration

1. Open `http://immich.local:8080` in your browser
2. Configure system settings through the web interface
3. Set up email notifications (optional)
4. Configure backup settings

## Validation

Verify your installation by checking:

```bash
# ZFS pools and datasets
zfs list

# Docker containers
docker ps

# Service status
systemctl status immich-app
systemctl status nixmich

# Network connectivity
ping immich.local  # From another device on the network
```

## Troubleshooting

### Common Issues

**Immich not accessible at hostname.local**
- Check Avahi service: `systemctl status avahi-daemon`
- Verify firewall ports: `systemctl status firewall`

**Docker containers not starting**
- Check ZFS datasets are mounted: `zfs mount -a`
- Verify file permissions on data directories
- Check Docker service: `systemctl status docker`

**WebUI admin panel not accessible**
- Verify Caddy is running: `systemctl status caddy`
- Verify the WebUI service: `systemctl status nixmich`
- Check port 8080 is open: `ss -tlnp | grep 8080`

**Configuration changes not applying**
- Check NixOS rebuild output for errors
- Verify all .nix files have correct syntax: `nixos-rebuild test`

### Log Files

Check these logs for debugging:
- Immich: `journalctl -u immich-app`
- WebUI: `journalctl -u nixmich`
- Caddy: `journalctl -u caddy`
- Docker: `journalctl -u docker`

## Next Steps

After successful deployment:

1. **Setup Backups**: Configure USB backup through the WebUI
2. **Remote Access**: Configure Tailscale or other remote access methods
3. **Email Notifications**: Set up email alerts for system events
4. **System Monitoring**: Review logs and set up monitoring as needed

## File Locations Reference

- **NixOS Config**: `/etc/nixos/`
  - `nixconfig.json`: User-configurable settings
  - `*.nix`: Modular configuration files
- **Immich Compose**: `/tank/immich-compose/`
- **Immich Configuration**: `/tank/immich/immich-config.json`
- **WebUI Binary**: `/root/nixmich-prod/nixmich`
- **Photo Storage**: `/tank/immich/library/`
- **Database**: `/tank/pgdata/`
- **Config Backup**: `/tank/config-backups/`

Your NixOS Immich WebUI system is now ready for use!
