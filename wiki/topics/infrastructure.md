---
topic: infrastructure
type: codebase
last_compiled: 2026-09-28
source_count: 10
status: active
---

# infrastructure

## Purpose [coverage: high -- 8 sources]
Build, packaging, service, installer, and CI for the project: the Makefile targets (X11 vs Wayland build), the per-user systemd unit, the system-wide unit and installer, udev/libinput rules, goreleaser `.deb`/binary release, Debian source packaging, and GitHub Actions for test/lint/release.

## Architecture [coverage: high -- 8 sources]
- [Makefile](../../Makefile) -- `build` (`go build -o mwb ./cmd/mwb`), `build-wayland` (`CGO_ENABLED=1 go build -tags wayland`, needs libei), `install` (= `build install-only`), `install-wayland` (= `build-wayland install-only`), `install-only` (binary -> `~/go/bin/mwb`, unit -> `~/.config/systemd/user/mwb.service`, `daemon-reload`), `uninstall`, `clean`, `test`, `fmt`, `lint`, `check` (fmt+lint+test), `bump` (build/test/fmt/lint, clean-tree check, `svu next` tag + push).
- [mwb.service](../../mwb.service) -- per-user unit: `After=`/`PartOf=graphical-session.target`, `ExecStart=%h/go/bin/mwb`, `Restart=on-failure`, `WantedBy=graphical-session.target`. All settings come from `config.toml`.
- `packaging/` -- `mwb.service` (system-wide variant: `ExecStart=/usr/local/bin/mwb`, `WantedBy=default.target`), `99-mwb.rules` (uinput perms), `99-mwb-libinput.rules` (flat accel for `mwb-mouse`), `postinstall.sh` (deb), `com.mwb.agent.plist` (macOS).
- [scripts/install.sh](../../scripts/install.sh) -- 6-step root installer (`apt-get` deps `ca-certificates curl xdotool xclip x11-xserver-utils`, uinput + udev rules, `input` group, download `mwb-linux-<arch>` from GitHub releases into `/usr/local/bin`, config template, `/etc/systemd/user/mwb.service`).
- [.goreleaser.yaml](../../.goreleaser.yaml) -- `CGO_ENABLED=0`, linux amd64/arm64, `-trimpath`, `-X main.version={{.Version}}`, raw-binary archive `mwb-linux-{{ .Arch }}`, nfpm `.deb` (`bindir: /usr/local/bin`, deps `xdotool xclip x11-xserver-utils`, `packaging/mwb.service` -> `/usr/lib/systemd/user/`), `checksums.txt`.
- `debian/` -- Debian source packaging (control, rules, changelog, `mwb.1`, udev, tests, watch).
- [.github/workflows/test.yml](../../.github/workflows/test.yml) -- on push/PR to `main`: job `test` (`go test -race ./...`, `go vet ./...`, cross-compile `GOOS=linux GOARCH=arm64 go build ./...`) and job `lint` (`golangci/golangci-lint-action@v9`, `version: v2.13.1`).
- [.github/workflows/release.yml](../../.github/workflows/release.yml) -- on `v*` tags: `goreleaser-action@v7` `release --clean`.
- Both workflows use `actions/checkout@v7`, `actions/setup-go@v7` with `go-version: stable`, and `FORCE_JAVASCRIPT_ACTIONS_TO_NODE24`.
- [go.mod](../../go.mod) -- `go 1.25.0`; `BurntSushi/toml v1.6.0`, `godbus/dbus/v5 v5.2.2`, `jezek/xgb v1.3.1` (new: persistent X11 connection for cursor polling, replacing per-tick `xdotool getmouselocation`), `golang.org/x/crypto v0.54.0`, `golang.org/x/sys v0.47.0` (now a direct requirement).

## Talks To [coverage: high -- 5 sources]
- **systemd user manager** -- runs the daemon under `graphical-session.target`; `mwb gui` and (dormant) [selfupdate](selfupdate.md) call `systemctl --user`.
- **udev / libinput** -- rules grant `/dev/uinput` to group `input` and tag `mwb-mouse`.
- **GitHub Actions / goreleaser / GitHub Releases** -- CI and release; `install.sh` downloads `releases/latest/download/mwb-linux-<arch>` (or `MWB_VERSION`).
- **apt** -- installer and `.deb` dependencies.
- Builds the [entrypoint](entrypoint.md) binary; `-tags wayland` enables the [capture](capture.md) portal driver.

## API Surface [coverage: medium -- 2 sources]
Build/deploy surface, not code: `make build|build-wayland|install|install-wayland|install-only|uninstall|clean|test|fmt|lint|check|bump`; `curl ... scripts/install.sh | sudo bash` with optional `MWB_VERSION`.

## Data [coverage: medium -- 3 sources]
No runtime data. Install locations: per-user `~/go/bin/mwb` + `~/.config/systemd/user/mwb.service`; system-wide `/usr/local/bin/mwb`, `/etc/systemd/user/mwb.service` (installer) or `/usr/lib/systemd/user/mwb.service` (.deb), `/etc/udev/rules.d/99-mwb-uinput.rules` and `99-mwb-libinput.rules`, `/etc/modules-load.d/uinput.conf`. Config `~/.config/mwb/config.toml`: installer sets dir `0700`, file `0600` (unconditionally, also for pre-existing configs).

## Key Decisions [coverage: high -- 6 sources]
- **CI/lint bumps (2026-08-26 to 2026-09-15)** -- `golangci-lint` v2.10.1 -> v2.13.1 (`745dddd`, #46) because `stable` Go resolved to 1.27 and only a Go-1.27-built lint binary can load its stdlib; `actions/checkout` 6 -> 7 (`8b3fcc8`, 2026-07-02) and `actions/setup-go` 6 -> 7 (#38, 2026-08-03); an arm64 cross-compile step added since releases ship arm64 but the evdev grab uses raw syscall numbers that can break per-arch.
- **Legacy `mwb-linux.service` cleanup (v0.6.3, 2026-09-15)** -- both `postinstall.sh` and `install.sh` disable and remove a root-level `mwb-linux.service` (and its `.d` dir) before installing the user unit, so an old system service does not fight the new one.
- **`xinput` dropped from installer deps and docs (2026-09-28, `bffa8c3`; EVIOCGRAB replaced xinput in `0717189`, 2026-07-30)** -- `install.sh` no longer installs `xinput`; the PR template's safety checklist now covers EVIOCGRAB isolation (`kill -9` mid-switch must restore local input).
- **Post-install messages recommend receive-only `mwb` first**, bidirectional (`mwb -bidi -edge left`) as optional.
- **`WantedBy=graphical-session.target`, not `default.target`** (per-user unit) -- the Wayland env (`WAYLAND_DISPLAY`, `XDG_SESSION_TYPE`) is imported by the session, not at login. Starting earlier made the daemon see only `DISPLAY=:0`, take the X11 path, arm capture before the desktop rendered, and **lock the session at login**. `PartOf` ties lifecycle to the session.
- **Per-user install, no sudo** -- `make install` writes to `~/go/bin` and `~/.config/systemd/user`; with sudo it lands under root where the `--user` service can't find it (#23).
- **Wayland is a separate build target** (`build-wayland`) to keep the default build cgo-free; releases are cgo-free, i.e. X11-only. See [wayland-x11-dual-path](../concepts/wayland-x11-dual-path.md).
- **Flat libinput accel rule** ships with the `INPUT_PROP_POINTER` fix to kill Wayland cursor wobble (#5).
- **Public docs pruned (2026-08-03, `d3617fe`)** -- `docs/debian-readiness.md` no longer exists; docs are `architecture.md`, `file-transfer.md`, `README.md`.

## Gotchas [coverage: high -- 5 sources]
- `install-wayland` installs the Wayland binary and does not rebuild as X11; `install` builds X11.
- The system-wide units (`packaging/mwb.service` and the unit embedded in `install.sh`) still use `WantedBy=default.target` and `/usr/local/bin/mwb`, unlike the per-user `mwb.service`; they carry the login-lock risk described above. Keep the three in sync deliberately. Only the packaging unit lost its "(bidirectional)" description and had a `gdg` -> `gdm` comment typo fixed in v0.6.3.
- The fork ships no releases, so `install.sh`, the `.deb`, and [selfupdate](selfupdate.md) all fetch/produce upstream's X11-only cgo-free binaries; on Wayland use `make install-wayland`.
- `mwb.service` `ExecStart=%h/go/bin/mwb` means a `.deb`/installer binary in `/usr/local/bin` is not what the per-user unit runs; a stale `ExecStart` once hid fixes.
- CI `go-version: stable` floats: new Go releases can break lint until `golangci-lint` is bumped.

## Sources
- [Makefile](../../Makefile)
- [mwb.service](../../mwb.service)
- [packaging/mwb.service](../../packaging/mwb.service)
- [packaging/postinstall.sh](../../packaging/postinstall.sh)
- [scripts/install.sh](../../scripts/install.sh)
- [.goreleaser.yaml](../../.goreleaser.yaml)
- [.github/workflows/test.yml](../../.github/workflows/test.yml)
- [.github/workflows/release.yml](../../.github/workflows/release.yml)
- [go.mod](../../go.mod)
- [CHANGELOG.md](../../CHANGELOG.md)
