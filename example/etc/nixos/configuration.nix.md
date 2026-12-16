# configuration.nix setup

The program does not touch the `configuration.nix` file. For this reason, you will need to make a couple of changes AFTER ~~running the installation script from the binary~~ copying over the various .nix files but BEFORE running the `nixos-configuration switch` command

## Required Changes to configuration.nix

### 1. Add Module Imports

In your `/etc/nixos/configuration.nix` file, add the following imports to the `imports` section:

```nix
{
  imports = [
    #  existing imports
    ./hardware-configuration.nix

    # Add these:
    ./modules/system.nix
    ./modules/zfs.nix
    ./modules/admin.nix
    ./modules/networking.nix
    ./modules/immich.nix
    ./modules/remoteaccess.nix
  ];
}
```

Keep the example modules under `/etc/nixos/modules/`. On NixOS 26.05, a root-level `/etc/nixos/system.nix` may be treated as the system configuration by `nixos-rebuild`. The WebUI reads `/etc/nixos/nixconfig.json`, while the modules read `./nixconfig.json`; symlink `/etc/nixos/modules/nixconfig.json` to `../nixconfig.json` so they share the same settings.

### 2.  Hostname Configuration

Comment out the below lines:
```nix
networking.hostName = "nixos"; # Define your hostname.

time.timeZone = "America/New_York";

```
