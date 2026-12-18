# icloud-photos-offloader

A Windows CLI tool to incrementally offload iCloud Photos to a local drive or USB storage (network drives or remapped paths are untested), freeing iCloud quota without deleting originals until a verified bit-for-bit copy exists at the destination.

## Status

This is a personal tool shared in case it helps someone with a similar problem. It is **not** actively maintained. Issues and pull requests may be read but are not guaranteed a response or fix. Use at your own risk.

## Why this exists

The standard options for bulk-exporting iCloud Photos on Windows are too manual (icloud.com zip download: slow, error-prone, 1000 files max, no sort or filter, awkward/limited bulk selection).

There are solid, well-maintained cloud/API-based tools such as [icloudpd](https://github.com/icloud-photos-downloader/icloud_photos_downloader), [icloud-photos-sync](https://github.com/steilerDev/icloud-photos-sync), and [pyicloud](https://github.com/timlaing/pyicloud) (as well as [icloud.js](https://github.com/foxt/icloud.js), though it sees fewer updates). They interact with Apple's iCloud servers directly via the same private, mostly undocumented endpoints that iCloud.com uses, which can break without notice if Apple changes things.

The practical downside is operational: these tools typically require periodic re-authentication (2FA/2SV flows, session expiry, policy changes). With Advanced Data Protection (ADP) enabled, getting access to iCloud.com for those tools makes enabling "Access iCloud Data on the Web" and dealing with PCS trust tokens mandatory, which broadens the ADP trust perimeter compared to keeping web access disabled.

Because this light tool relies on the native Apple client, you get zero credential management overhead:

iCloud for Windows authenticates as a ["trusted device"](https://support.apple.com/en-us/108756) and [maintains its own session](https://support.apple.com/fr-fr/guide/security/sec973254c5f/web).

In practice, that means:

- No Apple ID credentials or session cookies to store.
- No 2FA/2SV interruptions requiring re-authentication every (typically every ~60 days).
- No PCS (Private Cloud Storage) trust token management (Apple typically rotates these every 30 days at most, often less).
- Full Advanced Data Protection (ADP) compatibility out of the box, operating within the standard ADP encryption boundary.
- No need to enable "Access iCloud Data on the Web"; which would otherwise narrow the Advanced Data Protection scope.

## How it works

1. Scans `C:\Users\<you>\Pictures\iCloud Photos\Photos` (configurable via `-src`, auto-detected from the registry when possible)
2. Determines a per-file archive date:
   - On this tool's tested iCloud for Windows installation, NTFS creation time (`ctime`) commonly matches the photo/video capture date when it predates the filesystem modification time (`mtime`). This is treated as a fast path, not as a Windows, Apple, or iCloud API guarantee.
   - When `ctime` does not predate `mtime`, the tool queries the Windows Shell property store for `System.ItemDate`, which normally reflects embedded media metadata such as EXIF capture date or container date.
   - If neither source yields a usable date, it falls back to filesystem `mtime`.
3. Validates each file's container header (magic number) before copying, to catch corruption already present at the source before wasting a full copy.
4. Sorts files oldest-first and selects just enough to bring total iCloud usage down to the target quota
5. Handles conflicts safely: If a file with the same name already exists at the destination, the tool hashes both. If they are identical, it skips the copy. If they differ, it renames the incoming file (e.g., IMG_1234_(1).HEIC) to preserve both versions.
6. Copies selected files to the destination, computing SHA-256 in-flight at no extra I/O cost.
7. Verifies integrity by re-reading every copied file from the destination and matching its hash against the write-time hash.
8. Purges: Only then, if `-softdelete` or `-delete` was passed, removes source files whose copy was individually verified. Files that failed verification are never deleted and are listed in the final report. For `-softdelete`, deletion success is confirmed by polling the filesystem afterwards rather than trusting the Shell, since the recycle operation is asynchronous

Ctrl+C is handled gracefully at every stage: in-progress copies are aborted and partial destination files are removed.

## Requirements

- **iCloud for Windows** installed and signed in, with the Photos library syncing to your PC.
- Network access to `www.icloud.com:443` if your library contains **placeholders** (files not yet downloaded locally).
- Enough free space on the **host drive** to cache hydrated placeholders during the copy, plus a 2 GB safety margin (checked in pre-flight).
- The Cloud Files API infrastructure (`cldflt.sys`), which ships with Windows and is serviced via OneDrive updates — iCloud for Windows depends on it.

## Build

Built and tested with Go 1.26 to 1.27.
Requires `golang.org/x/sys`.

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w -buildid=" -o icloud-photos-offloader.exe .
```

## Usage

```powershell
.\icloud-photos-offloader.exe -dst D:\Archive\iCloud -target 43

# After verifying the manifest: 
.\icloud-photos-offloader.exe -dst D:\Archive\iCloud -softdelete
```

### Flags

| Flag | Default | Description |
|---|---|---|
| `-dst` | *(required)* | Destination folder |
| `-src` | Auto-detected from registry; fallback `C:\Users\<you>\Pictures\iCloud Photos\Photos` | iCloud Photos source folder |
| `-target` | `43.0` | Target iCloud usage in GB after offload |
| `-softdelete` | off | Send verified sources to the Windows Recycle Bin |
| `-delete` | off | Permanently delete verified sources |

Note: `-softdelete` and `-delete` are mutually exclusive.

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Success (or user-cancelled at a prompt) |
| `1` | Usage or pre-flight error (missing flag, insufficient space, inaccessible path) |
| `2` | Run completed but integrity verification failures were detected — no failed file was deleted |

## Output

A `manifest_YYYYMMDD_HHMMSS.csv` is written to the destination folder on every run that reaches the transfer stage, regardless of outcome. Columns: `action` (`copy` / `skip` / `rename`), `src_path`, `dst_path`, `size_bytes`, `mtime`, `sha256_src`, `sha256_dst`, `verified`, `deleted`.

The manifest is written once after verification, then **rewritten after the purge phase** with the final `deleted` status per file, giving a complete audit trail of what was archived and what was removed from iCloud.

## ⚠️ Data safety: read before using!

**This tool moves irreplaceable personal photos. Treat it accordingly.**

- Test first: Run without any delete flag. Inspect the manifest CSV. Only proceed with deletions once you are confident the destination is intact.
- Deletion propagates: The tool never touches Apple servers directly, but deleting a local file inside the iCloud sync folder will propagate the deletion to iCloud and all your devices. That is the point of the tool — make sure your backup is solid first.
- Failures are kept: Files that fail hash verification or header validation are never deleted, regardless of flags.
- Hardware trust: A bit-for-bit hash match at copy time does not protect against the destination drive failing six months later. Keep a second backup of the archive.
- No warranty: The author provides no warranty of any kind. Test on a small batch first.

## License

This project is licensed under the [GNU General Public License v3.0](https://www.gnu.org/licenses/gpl-3.0.en.html).

See the [LICENSE](LICENSE) file for the full license text.