# helium-sync

Back up and synchronize Helium browser profile data to S3 or to any rclone remote.

This is a fork of [stonespren/helium-sync](https://github.com/stonespren/helium-sync). It changes these items:

- It reads the profile from a ZFS snapshot. Helium can stay open during a sync.
- It keeps restorable backups. Each sync with changes is a backup.
- It supports all rclone remotes (for example Nextcloud over WebDAV, and rclone `crypt` for client-side encryption) and S3-compatible endpoints.
- It includes LevelDB `.ldb` files. Without these files, extension data cannot be restored.
- It detects a running Helium correctly. Upstream does not see the `SingletonLock` symlink.

## What it does

helium-sync copies a subset of the Helium profile to a remote. A systemd user timer starts it at an interval. Each run does these steps:

1. Take a ZFS snapshot of the dataset that holds the profile.
2. Read the included files from the snapshot. Calculate a SHA-256 checksum for each changed file.
3. Upload the file contents that the remote does not have.
4. Write a manifest. The manifest records the checksum of each file at that time.
5. Destroy the snapshot.

The default include list is: `Preferences`, `Bookmarks`, `History`, `Extensions/`, `Local Extension Settings/`.

The default exclude list is: `Cookies`, `Login Data`, `Web Data`, `Network`, `Cache`, `GPUCache`, `Code Cache`, `Service Worker`, `Sessions`. An exclude name agrees with one full path component.

You can change both lists in the configuration.

## Installation

### Arch Linux (AUR)

```
git clone https://github.com/Wouter0100/helium-sync.git
cd helium-sync/packaging/arch
makepkg -si
```

### From source

Requirements: Go 1.26+. The AWS CLI v2 is necessary only for `scripts/setup.sh`.

```
git clone https://github.com/Wouter0100/helium-sync.git
cd helium-sync
CGO_ENABLED=0 go build -o helium-sync ./cmd/helium-sync/
sudo install -Dm755 helium-sync /usr/bin/helium-sync
```

## Setup

Run the setup script:

```
./scripts/setup.sh
```

The script will:

1. Install required dependencies (if on Arch Linux)
2. Configure AWS credentials (uses existing `~/.aws/credentials` or creates new)
3. Select or create an S3 bucket
4. Set the Helium browser config path (default: `~/.config/net.imput.helium/`)
5. Detect existing profiles
6. Set the sync interval
7. Create and enable the systemd timer
8. Optionally run an initial sync

### Non-interactive setup

```
./scripts/setup.sh --non-interactive --config /path/to/config.json
```

### Uninstall

```
./scripts/setup.sh --uninstall
```

## CLI usage

```
helium-sync sync                      # sync all profiles
helium-sync sync --profile Default    # sync one profile
helium-sync backups                   # list the restorable backups
helium-sync restore                   # restore the current remote state
helium-sync restore --at 20261130T09  # restore the backup whose stamp starts with this value
helium-sync prune                     # apply the retention policy now
helium-sync status
helium-sync config [-e]
helium-sync logs
helium-sync --enable | --disable
```

A backup stamp is UTC time in the format `YYYYMMDDTHHMMSSZ`. `helium-sync backups` also shows the local time.

Before you restore, close Helium. The restore replaces the included files. It also removes included files that the backup does not contain. This prevents LevelDB from replaying a newer log over the restored tables.

## ZFS snapshots

helium-sync takes a snapshot named `<dataset>@helium-sync-<time>` and destroys it after the run. It removes snapshots older than one hour that a stopped run left behind.

Give your user the ZFS permissions on the dataset that holds the Helium directory. Do this one time:

```
findmnt -n -o SOURCE --target ~/.config/net.imput.helium   # shows the dataset
sudo zfs allow "$USER" snapshot,destroy,mount <dataset>
```

The `snapshot` setting controls the behavior:

| Value | Behavior |
|---|---|
| `auto` (default) | Use a snapshot if possible. If no snapshot is possible and Helium is running, skip the profile. |
| `zfs` | Always use a snapshot. If the snapshot fails, the run fails. |
| `none` | Never use a snapshot. If Helium is running, skip the profile. |

When Helium runs, helium-sync never writes to the profile. If the remote has changes from a different device, the sync stops. Close Helium and sync again to get these changes.

## Configuration

Config file: `~/.config/helium-sync/config.json`

Example for Nextcloud with client-side encryption, which backs up the full profile without caches:

```json
{
  "helium_dir": "/home/user/.config/net.imput.helium",
  "backend": "rclone",
  "rclone_remote": "nextcloud-crypt:Backups/helium-sync",
  "snapshot": "auto",
  "include_paths": ["."],
  "exclude_names": ["Cache", "Code Cache", "GPUCache", "DawnCache", "GrShaderCache",
                    "ShaderCache", "Service Worker", "blob_storage", "Crashpad",
                    "Safe Browsing", "optimization_guide_model_store"],
  "keep_last": 10,
  "keep_daily": 14,
  "sync_interval_minutes": 60,
  "log_level": "info"
}
```

| Key | Default | Meaning |
|---|---|---|
| `backend` | `s3` | `s3` or `rclone`. |
| `rclone_remote` | | An rclone remote and path, for example `cloud:Backups/helium-sync`. helium-sync reads your `rclone.conf`. |
| `s3_bucket`, `s3_region`, `aws_profile` | | S3 settings. |
| `s3_endpoint` | AWS | The URL of an S3-compatible service. |
| `s3_path_style` | `false` | Use path-style addressing. Many S3-compatible services need this. |
| `sse_s3` | `false` | Request S3 server-side encryption. |
| `require_encryption` | `true` | Refuse to run if the remote does not encrypt on this computer. See [Encryption](#encryption). |
| `snapshot` | `auto` | See [ZFS snapshots](#zfs-snapshots). |
| `include_paths` | see above | Paths relative to the profile directory. `.` includes the full profile. |
| `exclude_names` | see above | Path components to skip. |
| `keep_last` | 10 | Keep this number of the newest backups. |
| `keep_daily` | 14 | Also keep the newest backup of each of this number of days. Set `-1` to keep no daily backups. |
| `sync_profiles` | all | Profile names to sync. |

`scripts/setup.sh` writes an S3 configuration only, with `require_encryption` set to `false`. For the rclone backend, write the config file yourself.

### Encryption

helium-sync does not encrypt data itself. An rclone `crypt` remote encrypts the file contents and the file names on this computer, before the upload.

1. Make a `crypt` remote that wraps your storage remote, for example with `rclone config`.
2. Set `rclone_remote` to the `crypt` remote.
3. Keep a copy of the `crypt` passwords outside this computer. Without them, you cannot restore.

By default, `require_encryption` is `true`. Then helium-sync refuses to start if the remote is not a `crypt` remote, or an `alias` of one. The S3 backend always fails this check, because with `sse_s3` the provider holds the key. To use a remote without encryption, set `require_encryption` to `false`.

## Remote layout

```
helium-profiles/<profile>/
├── manifest.json                 current state
├── manifests/<stamp>.json        one manifest for each backup
└── objects/<aa>/<sha256>         file contents, stored one time
```

helium-sync stores each file content one time, also when more backups use it. helium-sync writes the manifest after the uploads. If an upload or a download fails, helium-sync does not write a manifest, and the next run tries again.

## Retention

A sync with changes makes a backup. helium-sync keeps the `keep_last` newest backups, and the newest backup of each of the `keep_daily` newest days. Once a day, the sync removes the other backups and the file contents that no remaining backup uses. `helium-sync prune` does this immediately.

## Conflict resolution

- Background sync uses last-writer-wins (based on `last_sync_timestamp`).
- Manual sync shows a summary of differences when both sides changed.
- The `restore` command always prompts before overwriting.

## Troubleshooting

### "Helium is running and no snapshot is available"

The profile is not on ZFS, or your user does not have the ZFS permissions. See [ZFS snapshots](#zfs-snapshots). You can also close Helium.

### "another device changed <profile>"

Helium is running and the remote has changes from a different device. Close Helium and run `helium-sync sync`.

### "another sync is already running"

A previous sync process is still running or crashed without releasing its lock. If no sync is running, remove the lock file:

```
rm ~/.config/helium-sync/helium-sync.lock
```

### AWS credential errors

Check your credentials:

```
aws sts get-caller-identity --profile <your-profile>
```

Re-run setup to reconfigure:

```
./scripts/setup.sh
```

### Timer not running

Check timer status:

```
systemctl --user status helium-sync.timer
systemctl --user status helium-sync.service
```

Re-enable:

```
helium-sync --enable
```

### Check logs

```
helium-sync logs
```

Or read the log file directly:

```
cat ~/.local/state/helium-sync/helium-sync.log
```

## Known limitations

- Sync is not real-time. It runs on a timer interval.
- Snapshots need ZFS. Other file systems need Helium to be closed during a sync.
- Concurrent edits to the same profile from more than one device between syncs give last-writer-wins for each file.
- Prune does not lock the remote. Do not run prune while a different device syncs the same profile.
- The remote layout is not compatible with upstream helium-sync.
- Log rotation keeps only one rotated file (10MB max per file).

## Data loss risk

**This tool changes browser profile data.** Synchronization across devices has risks:

- A corrupted file on one device can go to the other devices. Use `restore --at` to go back to an earlier backup.
- Last-writer-wins conflict resolution can discard changes.
- A restore overwrites local profile data.

**Back up your profile data before first use.**

## Bug reporting

File issues at the project repository. Include:

1. Output of `helium-sync status`
2. Relevant log entries from `helium-sync logs`
3. Your OS and Helium version
4. Steps to reproduce the issue

Do not include credentials or other secrets in bug reports.
