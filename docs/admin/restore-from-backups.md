NOTE: just draft with notes for admins to retore in command line. there is currently no UI restore

## Optional: verify/repair parity files (par2)

If parity was enabled for the backup, the `config/` folder contains `.par2` files next to the latest `config-YYYYMMDD-HHMMSS.zip`: a `config-YYYYMMDD-HHMMSS.zip.par2` index file plus one or more `.vol*.par2` recovery files. Parity currently covers the config/database archive only, not `library/`.

Keep all `.par2` files together with the zip, verify/repair the archive with a PAR2 client, then unzip:
- macOS: ModernPAR - https://github.com/smandable/ModernPAR
- Windows: MultiPar - https://github.com/Yutaka-Sawada/MultiPar (or legacy QuickPar - http://quickpar.org.uk/)
- Linux: `par2 verify <zip>.par2` then `par2 repair <zip>.par2` (par2cmdline - https://github.com/Parchive/par2cmdline)

If no `.par2` files are present, skip this step; parity data is optional and not required to restore normal files.

1. setup server like it's a fresh server - DO NOT start Immich yet. Mount the backup drive and unzip the latest `immich-server-backup/config/config-YYYYMMDD-HHMMSS.zip`.
   - The backup is a plain `library/` mirror plus `config/` zip, so restoring only needs read access to the disk; it does not need to be writable on the restore host. On Linux, HFS+/APFS disks are usually easiest to read on macOS if no writable Linux driver is available.
2. copy (replace existing one from fresh install) `essential/nixconfig.json` from latest backup into `/etc/nixos/nixconfig.json`
3. copy (replace existing one from fresh install) `essential/immich-config.json` from backup into `/tank/immich/immich-config.json`
4. copy (preferrably using rsync -a) the `immich-server-backup/library/` folder contents from backups into `/tank/immich/library/`
5. [official instructions from Immich](https://docs.immich.app/administration/backup-and-restore/#manual-backup-and-restore). They are modified below for the expected environment:
```
cd /tank/immich-compose
docker compose down -v
rm -rf /tank/immich/pgdata/*
docker compose pull
docker compose create
docker start immich_postgres
sleep 10
gunzip --stdout "/path/to/backup/dump.sql.gz" \
| sed "s/SELECT pg_catalog.set_config('search_path', '', false);/SELECT pg_catalog.set_config('search_path', 'public, pg_catalog', true);/g" \
| docker exec -i immich_postgres psql --dbname=postgres --username=<DB_USERNAME>
docker compose up -d
```
