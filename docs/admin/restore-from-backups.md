NOTE: just draft with notes for admins to retore in command line. there is currently no UI restore

## Optional: verify/repair parity files (par2)

If parity was enabled for the backup, the `.par2` files are stored at the backup root (`immich-server-backup/`) next to `library/` and `config/`:
- Normal backup: `backup.par2` (index) plus one or more `backup.vol*.par2` recovery volumes.
- Split large library: numbered sets `backup-001.par2`, `backup-002.par2`, … each with matching `.vol*.par2` recovery volumes.
- `backup-parity.txt` lists every index generated for that snapshot.

Parity protects the current backup snapshot only: every regular file under `library/` plus that snapshot's `config/config-YYYYMMDD-HHMMSS.zip`. Symlinks and special files are skipped, and older config zips are not covered.

Keep all `.par2` files together in the backup root, verify/repair each index with a PAR2 client from that directory (or configure the client's basepath there), then restore files:
- macOS: ModernPAR - https://github.com/smandable/ModernPAR
- Windows: MultiPar - https://github.com/Yutaka-Sawada/MultiPar (or legacy QuickPar - http://quickpar.org.uk/)
- Linux (par2cmdline - https://github.com/Parchive/par2cmdline): from the mounted `immich-server-backup/` directory run `par2 verify backup.par2` then `par2 repair backup.par2`.
  - For numbered sets, repeat `par2 verify` / `par2 repair` for **every** `backup-NNN.par2` index listed in `backup-parity.txt` (not the `.vol*.par2` volumes).
  - Repair may require free space or a writable filesystem; copy the whole backup folder to writable local storage first if needed.

If no `.par2` files are present, skip this step; parity data is optional and not required to restore normal files.

1. setup server like it's a fresh server - DO NOT start Immich yet. Mount the backup drive (and run the optional parity repair above if desired), then unzip the latest `immich-server-backup/config/config-YYYYMMDD-HHMMSS.zip`.
   - The backup is a plain `library/` mirror plus `config/` zip, so restoring only needs read access to the disk when parity repair is not needed; it does not need to be writable on the restore host. On Linux, HFS+/APFS disks are usually easiest to read on macOS if no writable Linux driver is available.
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
