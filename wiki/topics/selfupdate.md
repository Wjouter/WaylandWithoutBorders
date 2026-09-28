---
topic: selfupdate
type: codebase
last_compiled: 2026-09-28
source_count: 7
status: active
---

# selfupdate

## Purpose [coverage: high -- 5 sources]
`internal/selfupdate` replaces the running `mwb` binary with the latest published GitHub release of `lucky-verma/mwb-linux` (`Repo`). Every download is checked against the SHA-256 in the release's `checksums.txt` and installed with an atomic rename. **Status in this fork: dormant.** Commit `bffa8c3` (2026-09-28) removed the only caller: [main.go](../../cmd/mwb/main.go) no longer imports the package, and `mwb update` now prints `mwb update is disabled in this fork; rebuild from source: git pull && make install-wayland` to stderr and exits 1. The package still compiles and its tests still run; it is kept so upstream merges stay clean. The README "Updating" section and command table still describe `mwb update` and are stale for this fork.

## Architecture [coverage: high -- 5 sources]
- [selfupdate.go](../../internal/selfupdate/selfupdate.go) -- pure mechanics: `LatestRelease` (GitHub `releases/latest` API, rejects draft/prerelease), `AssetName` (`"mwb-linux-" + runtime.GOARCH`, must match the goreleaser `name_template`), `ParseVersion`/`IsNewer`, `ParseChecksums`, `download` (verify hash), `replaceBinary` (temp file `.mwb-update-*` in the destination dir, `Sync`, `Chmod`, `os.Rename`).
- [run.go](../../internal/selfupdate/run.go) -- orchestration: `Run(ctx, Options)` with `Options{CurrentVersion, CheckOnly, Force, Restart, Out}`, plus `validateRestart`, `validateInstallVersion`, `backupBinary`, `checkWritable`, `packageOwner` (dpkg), `runningUnit`/`restartUnit` (systemctl).
- [selfupdate_test.go](../../internal/selfupdate/selfupdate_test.go) -- 12 tests (version parsing, checksum parsing, host allow-list, atomic replace + mode, backup inode preservation, backup no-overwrite, restart argv, root `--restart` rejection).

Flow of `Run`: reject elevated `--restart` -> fetch latest release -> print installed/latest -> (`CheckOnly` stops here) -> refuse unversioned source build without `Force` -> stop if not newer and not `Force` -> `os.Executable` + `EvalSymlinks` -> if dpkg owns the path, print the `.deb` instructions and return -> find asset and `checksums.txt` -> `checkWritable` -> download checksums, then asset (verified) -> `backupBinary` -> `replaceBinary` -> restart handling.

## Talks To [coverage: medium -- 3 sources]
- **GitHub** over HTTPS only: `api.github.com`, `github.com`, `objects.githubusercontent.com`, `release-assets.githubusercontent.com` (`allowedHosts`, enforced on the initial URL and on every redirect via `CheckRedirect`, max 10 hops, 2 min client timeout).
- **`dpkg-query -S`** (5 s `probeTimeout`) to detect dpkg-owned binaries.
- **`systemctl --user is-active|restart mwb.service`** (`unitName`, 5 s timeout each).
- Release artifacts come from the goreleaser pipeline; see [infrastructure](infrastructure.md). Would be wired from [entrypoint](entrypoint.md) if re-enabled.

## API Surface [coverage: high -- 3 sources]
Exported: `Repo`, `Release`, `Options`, `Run`, `LatestRelease`, `AssetName`, `ParseVersion`, `IsNewer`, `ParseChecksums`.

Intended CLI (removed from `main.go` in `bffa8c3`; the flag set was `update` with `-check`, `-force`, `-restart`):
- `--check` -- report only.
- `--force` -- reinstall even when current, and the only way to replace an unversioned (`dev`) build.
- `--restart` -- `systemctl --user restart mwb.service` after install, only if the unit is active.

## Data [coverage: medium -- 2 sources]
- Reads `version` (set via `-ldflags -X main.version=` by goreleaser; `"dev"` otherwise) and the release JSON (capped at 4 MiB), `checksums.txt` (1 MiB), asset (`maxAssetSize` 128 MiB).
- Writes a hard-link backup `<exe>-<major.minor.patch>.bak` (label `dev` for source builds; `.1`, `.2`, ... up to `maxBackupAttempts` = 100 if the name exists) beside the binary, and the new binary in place.

## Key Decisions [coverage: high -- 4 sources]
- **Disabled in the fork (2026-09-28, `bffa8c3`)** -- upstream releases are X11-only cgo-free builds (`CGO_ENABLED=0`, no `wayland` tag); updating would silently replace a Wayland build. The fork publishes no releases, so `mwb update` refuses and points at `make install-wayland`. Package left in tree rather than deleted.
- **Elevated `--restart` rejected (v0.6.3, 2026-09-15)** -- `validateRestart` errors when `--restart` and `euid == 0`, because sudo's `systemctl --user` targets root's manager. Additionally, after any root install `Run` prints the manual `systemctl --user restart mwb.service` instruction instead of attempting it.
- **`--restart` (v0.6.2, 2026-08-03)** and **versioned hard-link backup + `--force` for source builds (v0.6.2)** -- `os.Link` keeps the old inode alive after the rename, is atomic and costs no extra disk; `IsNewer` treats an unparseable current version as older, so `validateInstallVersion` demands `--force` to avoid clobbering a source build.
- **dpkg-owned binaries are not replaced (2026-07-30, `80b00e3`, `3d2a7e1`)** -- prints the release URL and `sudo dpkg -i mwb-linux_*.deb` since no APT repo exists; probes are bounded with a context timeout.
- **Verify before touching disk** -- no `checksums.txt` or no entry for the asset means refusal; hash mismatch or empty body aborts before `backupBinary`/`replaceBinary`. Introduced with `mwb update`/`mwb version` (`cf9b2fd`, 2026-07-30).

## Gotchas [coverage: high -- 3 sources]
- `mwb update` currently exits 1 regardless of arguments; do not document it as working. README.md (Updating section, Commands table) has not been updated to match.
- `checkWritable` creates and removes a `.mwb-perm-*` temp file in the binary's directory; a `/usr/local/bin` install needs `sudo mwb update`, but then `--restart` is refused.
- Replacing a running executable is safe (old inode lives on), but the service keeps the old version until restarted.
- Backups accumulate; nothing prunes `*.bak` files.
- `AssetName` must stay in sync with `.goreleaser.yaml` (`mwb-linux-{{ .Arch }}`); `TestAssetName_MatchesGoreleaserTemplate` guards it.
- Pre-existing quirk: `IsNewer` ignores prerelease/build suffixes (`ParseVersion` cuts at `-`/`+`).

## Sources
- [internal/selfupdate/selfupdate.go](../../internal/selfupdate/selfupdate.go)
- [internal/selfupdate/run.go](../../internal/selfupdate/run.go)
- [internal/selfupdate/selfupdate_test.go](../../internal/selfupdate/selfupdate_test.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [CHANGELOG.md](../../CHANGELOG.md)
- [README.md](../../README.md)
- [.goreleaser.yaml](../../.goreleaser.yaml)
