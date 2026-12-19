<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/nzbduck-lockup-dark.svg">
    <img src="docs/brand/svg/nzbduck-lockup-light.svg" width="440" alt="NZBduck">
  </picture>
  <p>
    <img src="https://img.shields.io/badge/Linux-14171C?style=for-the-badge&logo=linux&logoColor=FFD21F" alt="Linux">
    <img src="https://img.shields.io/badge/Go-1.26%2B-14171C?style=for-the-badge&logo=go" alt="Go 1.26+">
    <img src="https://img.shields.io/badge/SABnzbd-API-F97316?style=for-the-badge" alt="SABnzbd API">
    <a href="LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-FFD21F?style=for-the-badge" alt="GPL-3.0 or later"></a>
  </p>
  <p>Download from Usenet on Linux with one binary, an embedded web UI and a SABnzbd-compatible API.<br>
  Track disk reservations per filesystem and run repairs and extraction inside Bubblewrap.</p>
</div>

<details>
<summary><strong>Preview the web UI</strong> · Queue, disk report, history and mobile</summary>

#### DarkDuck Obsidian

![Paused queue with an encrypted release awaiting a password](assets/ui-queue-dark.png)

#### RubberDuck Daylight

![Download queue in the light theme](assets/ui-queue-light.png)

#### Disk report

![Reserved space, workspaces and unknown files left on disk](assets/ui-disk-dark.png)

#### History

![Choose whether to hide a history row or delete its published files](assets/ui-history-delete-modal.png)

#### Mobile

<img src="assets/ui-mobile-queue.png" width="320" alt="Queue and warning details on a phone">

</details>

## Installation

### A · Interactive installer (recommended)

Use a Linux terminal at least 80 columns wide and 24 rows tall. Install Git, Go 1.26+ and sudo first. Review [install.sh](install.sh) before running it as root.

```bash
curl -fsSL https://raw.githubusercontent.com/Nomadcxx/NZBduck/main/install.sh | sudo bash
```

The wizard checks dependencies, builds the UI and binaries, and offers to enable the systemd service. Choose **empty, separate directories** for downloads and completed files. For example, use `/srv/nzbduck/work` and `/srv/nzbduck/tv`. Leave optional paths blank to configure them later. For a completion root on another filesystem, give that category a private staging directory on the same filesystem as the completion root.

Open **[127.0.0.1:8080](http://127.0.0.1:8080)** on the host. For a remote server, forward the port with `ssh -L 8080:127.0.0.1:8080 user@server`. Set the admin password, copy the API keys and add a Usenet provider. To enable LAN access, change the listen address in setup and restart the service.

Run `sudo nzbduck-installer` to update or uninstall. Update preserves state and service overrides. Uninstall keeps the queue and settings by default. Removing the queue also loses root bindings. The installer leaves work, staging and completion directories intact.

<details>
<summary><strong>B · Debian, Ubuntu and Fedora packages</strong></summary>

Once packages appear on the [releases page](https://github.com/Nomadcxx/NZBduck/releases), download the file for your architecture and verify its checksum. Run the matching command from the download directory.

```bash
sudo apt install ./nzbduck*.deb
# Fedora
sudo dnf install ./nzbduck*.rpm
```

Packages include the service and account setup. Use the interactive installer above in configure-only mode, or configure the [service paths](#operations) and run `sudo systemctl enable --now nzbduck`. Use your package manager for upgrades and removal.

</details>

<details>
<summary><strong>C · Arch Linux (AUR)</strong></summary>

Install from the AUR with `yay -S nzbduck` or `paru -S nzbduck`, or build from [PKGBUILD](packaging/aur/PKGBUILD).

</details>

<details>
<summary><strong>D · Build from source</strong></summary>

Use Go 1.26+, GCC and G++ for CGO (`rapidyenc`), Node.js 22 and npm. Build the UI first so Go can embed `web/dist`.

```bash
git clone https://github.com/Nomadcxx/NZBduck.git
cd NZBduck
npm --prefix web ci
npm --prefix web run build
go build -p 2 -o nzbduck .
sudo go run -p 2 ./cmd/installer
```

For development, skip the last command and run the binary with a private state directory.

```bash
mkdir -m 700 ./local-state
./nzbduck -state "$PWD/local-state" serve
```

Install Bubblewrap, util-linux and coreutils. Add PAR2, UnRAR and 7-Zip for repair and extraction. The host must allow unprivileged user namespaces. Use filesystems that support `O_TMPFILE` and atomic no-replace renames.

</details>

## Disk accounting and isolation

| Operation | Guarantee |
| --- | --- |
| Bind | NZBduck locks roots and checks device, inode and marker identity. It uses `openat2` to reject symlinks. |
| Reserve | Before downloading, the worker checks the safety floor, SQLite headroom and existing commitments on each affected filesystem. |
| Stage | Archived jobs that fit in available memory stage temporary parts in a private `/dev/shm` `tmpfs` directory (`ram_cache_bytes` in `config.toml`; omit for automatic sizing, `0` to disable) and extract straight to disk, avoiding SSD write amplification while keeping published outputs synced and power-loss safe. |
| Repair and extract | Bubblewrap restricts what `par2`, `unrar` and `7z` can access. PAR2 recovery volumes download lazily only when full-file checksums prove repair is needed, and obfuscated uploads with per-article yEnc names or extensionless PAR2 files verify and repair automatically. |
| Publish | `renameat2(RENAME_NOREPLACE)` publishes the completed directory atomically and refuses to replace an existing target. The folder takes the job name, as in SABnzbd, with `job-ID` for an unsafe name and `.2` on a clash. A lone main file with a random name is renamed after the job. |
| Import and clean up | Move detection or an explicit claim releases tracked output. NZBduck reports unknown files and leaves them alone. |

```mermaid
flowchart LR
  clients["Sonarr · Radarr · Prowlarr"] -->|SAB API| duck
  mobile["Mobile clients<br/>nzb360 · LunaSea"] -->|SAB API| duck
  watch["Watch folder"] --> duck
  duck["NZBduck · one binary<br/>HTTP / SAB API · Web UI<br/>Worker · SQLite WAL"] --> sandbox["Bubblewrap<br/>par2 · unrar · 7z"]
  sandbox --> publish["Atomic publish<br/>Bound category roots"]
  publish --> importers["Plex2Jellyfin · Arr importers"]
  duck -->|/metrics| prometheus["Prometheus"]
```

## Moving from SABnzbd or NZBGet

Open **Import settings** in the web UI and upload `sabnzbd.ini` or `nzbget.conf`, or paste its contents. The preview lists providers and categories. **Test all** checks each connection, disabled providers included, and saves nothing. You pick the sections to apply. NZBduck appends providers unless you tick **Replace existing servers**, and skips a provider you already have with the same address and username. It never adopts SABnzbd or NZBGet folders, so bind fresh empty roots before you send jobs.

NZBGet has no category priorities, so an NZBGet import keeps the priorities you set. NZBduck decodes SABnzbd's `!!!encoded!!!` passwords and turns on TLS for any provider with a username.

For a CLI import, give the service account read access to the file and stop the service to release the state lock. Append `--import-keys` to a SABnzbd import to reuse its API keys.

```bash
sudo systemctl stop nzbduck
sudo -u nzbduck nzbduck -state /var/lib/nzbduck import-sab /path/to/sabnzbd.ini
# NZBGet: import-nzbget /path/to/nzbget.conf
sudo systemctl start nzbduck
```

In your client, select **SABnzbd** and point it at NZBduck. Both `/api` and `/sabnzbd/api` work. Give queue and history clients the full `api_key`. Use the add-only `nzb_key` for submissions. Match the category names and completion paths on both sides.

Integration tests cover [Sonarr, Radarr and Prowlarr in Docker](arr_e2e_test.go) and [Plex2Jellyfin watch-folder imports](testdata/p2j_test.go).

### Categories, per-drive work roots and library handoff

Create any category name you want (`tv`, `movies`, `audio`, `books`, `games`, `software`, `anime`, etc.). Every category uses the same three choices:

1. **Storage mode** — bind on the same drive as the main download folder (instant rename), on another drive with a private staging sibling (fast NVMe download then copy), or on another drive with a per-category **work directory** (`--work WORK_DIR` or `work_path` in the UI/API) so large releases (such as 50–150 GB games or 4K remuxes) download, repair, unpack and publish directly on that drive without touching the main download root.
2. **Content filter** (`content = "any" | "video" | "audio"`) — `any` keeps all files including `.iso`/`.exe`/`.bin` (default for custom categories), `video` requires video and rejects executables/disc images (default for `tv`/`movies`), and `audio` requires audio for library handoff and drops executables/disc images while keeping covers and NFOs.
3. **Finished-file handoff** — leave **Library folder** blank for watch-folder importers (Plex2Jellyfin, Sonarr, Radarr, Wizarrd), or set `library = "/path/to/LIBRARY"` on the same filesystem to atomically move verified release folders (`RENAME_NOREPLACE`, under the cleaned job name minus `{{password}}`) into populated folders such as Audiobookshelf or Games. Moved folders inherit the library's group and other-read permissions; name clashes stay in the completion root for review, and NZBduck never deletes or overwrites existing library files.
## Operations

The default state directory is `/var/lib/nzbduck` (mode `0700`, owner `nzbduck:nzbduck`). Run CLI commands as the service account.

```bash
systemctl status nzbduck
sudo -u nzbduck nzbduck -state /var/lib/nzbduck disk
sudo -u nzbduck nzbduck -state /var/lib/nzbduck queue
sudo -u nzbduck nzbduck -state /var/lib/nzbduck history
```

After an importer takes ownership, use `claim ID` in place of `history`. Use `retry ID` for a failed job. Inspect the disk report before authorizing cleanup.

For manual setup, create private work and staging roots owned by `nzbduck`. Give the shared media group access to the completion directories. Add each writable root to [the systemd drop-in](packaging/systemd/override.conf.example) at `/etc/systemd/system/nzbduck.service.d/override.conf` before binding it in the UI.

```ini
[Service]
SupplementaryGroups=media
ReadWritePaths=/srv/nzbduck/work /srv/nzbduck/tv
```

To let Docker containers on the same host reach NZBduck, list the bridge address after loopback, for example `listen = "127.0.0.1:8080,172.17.0.1:8080"`. NZBduck binds it even if Docker starts later.

Warnings appear in the web UI, the SAB `warnings` call and `/metrics`. Unclaimed output warns after an hour in a category with move detection (TV and movies by default) and after seven days elsewhere. Set `warn_days` on a category to change that. To have warnings pushed to you, set `notify_url` in `config.toml`. NZBduck POSTs each warning as plain text with `Title` and `Priority` headers once it has lasted ten minutes, so an [ntfy](https://ntfy.sh) topic URL works as it is. The web API never returns this URL.

Run `sudo systemctl daemon-reload && sudo systemctl restart nzbduck` after editing the drop-in. Scrape `/metrics` from localhost or use the full API key as a bearer token for remote Prometheus access.

## License

[GPL-3.0-or-later](LICENSE)

---

<a href="https://github.com/Nomadcxx"><img src="https://raw.githubusercontent.com/Nomadcxx/Nomadcxx/main/assets/rama-mark.svg" height="22" alt="RAMA"></a> — terminal-native tooling for the linux desktop.
[More projects →](https://github.com/Nomadcxx) · [Sponsor](https://github.com/sponsors/Nomadcxx) ❤️
