---
topic: entrypoint
type: codebase
last_compiled: 2026-09-28
source_count: 5
status: active
---

# entrypoint

## Purpose [coverage: high -- 5 sources]
`cmd/mwb/main.go` is the daemon entry point: it dispatches subcommands, parses flags/config, selects the stream-encryption scheme, creates the virtual input devices, opens the control and file listeners, and runs the reconnect loop that wires every other module together per connection (clipboard `Manager`, file sender, capture driver, `ReceiveLoop`). It selects the capture driver (Wayland portal vs X11) via `isWayland()`.

## Architecture [coverage: high -- 4 sources]
Key files:
- [main.go](../../cmd/mwb/main.go) -- `main`, `runSubcommand`, `isWayland`, and the `version` variable (stamped by goreleaser via `-ldflags -X main.version=...`, `"dev"` otherwise).
- [gui.go](../../cmd/mwb/gui.go) -- `runGUI`, see [config-gui](config-gui.md).

Startup order in `main`:
1. `os.Args[1] == "gui"` -> `runGUI(os.Args[2:])` and return.
2. `runSubcommand()` -> `version` / `--version` / `-version` prints `mwb <version>`; `update` is **disabled** (see below). Both run before `flag.Parse`.
3. Flags, `slog` setup, `config.Load` (default path `~/.config/mwb/config.toml`), config-vs-flag merging (`edge` falls back to config then `"right"`; `bidi = -bidi || cfg.Bidirectional`; clipboard = `cfg.ClipboardEnabled() && !-no-clipboard`).
4. `network.SetLegacyCrypto(cfg.LegacyCryptoEnabled())` before any connection (PowerToys 0.101 changed stream encryption; `legacy_crypto = true` selects the old one).
5. `input.CreateVirtualMouse("mwb-mouse")` / `CreateVirtualKeyboard("mwb-keyboard")`, a `network.Handler` with `InboundMultiplier` and `KeyboardLayout` (`input.ResolveKeyboardLayout`).
6. If `cfg.FileTransferEnabled()`: an `onFile` callback that routes inbound pushes to `activeClip.Load().HandleFileChannel`; `network.ListenFileChannel` on `cfg.ClipboardPort()`.
7. `network.ListenAndAccept(cfg.MessagePort(), ...)` (inbound only from `cfg.Host`), then the reconnect goroutine; `main` blocks on SIGINT/SIGTERM.

## Talks To [coverage: high -- 5 sources]
- **[config](config.md)** -- loads settings (edge, ports, multipliers, `SwitchModifier`, `EnabledEdges`, file-transfer, `legacy_crypto`).
- **[input](input.md)** -- virtual devices, keyboard layout.
- **[network](network.md)** -- `SetLegacyCrypto`, `ListenAndAccept`, `ConnectWithRetry`, `ListenFileChannel`, `FileSender`, `FilePuller`, `ReceiveLoop`, `Handler`.
- **[capture](capture.md)** -- `RunWayland` (portal) or `New`/`Run` with `GetScreenSizeXrandr` (X11) for bidi.
- **[clipboard](clipboard.md)** -- `NewManager`, `OnFileCopy`, `HandleActivation`, `HandleFileChannel`.
- **filetransfer** -- `EffectiveMaxSize` for the startup log line.
- **[selfupdate](selfupdate.md)** -- no longer imported (removed in `bffa8c3`).

## API Surface [coverage: high -- 3 sources]
Binary CLI, not a library.
- Flags: `-bidi`, `-edge` (left|right), `-no-clipboard`, `-debug`, `-config`.
- Subcommands: `mwb gui` (web config UI), `mwb version`, `mwb update` (stub: prints `mwb update is disabled in this fork; rebuild from source: git pull && make install-wayland` to stderr, exit 1; its `--check/--force/--restart` flags were removed from `main.go`).

## Data [coverage: medium -- 3 sources]
Process-lifetime state only: `sigCh`, `serverStop`, `activeClip` (`atomic.Pointer[clipboard.Manager]`), `activeMachineID` (`atomic.Uint32`, set per connection and reset with `CompareAndSwap` on teardown so the file listener can validate the peer), and the per-connection `clipMgr`, `cap`/`capStop`. Constant `fileDialTimeout = 10s` bounds outbound file-channel dials.

## Key Decisions [coverage: high -- 4 sources]
- **`mwb update` disabled in the fork (2026-09-28, `bffa8c3`)** -- selfupdate installs upstream's X11-only prebuilt release and would replace a Wayland build; the fork publishes no releases. The `update` case is kept as a stub so the verb gives guidance instead of falling into the daemon.
- **Bidirectional and clipboard controlled by config too (v0.6.x)** -- so the GUI can toggle them without editing the systemd unit; the CLI flag wins for `-no-clipboard`.
- **Dual-mode connect race** -- each loop iteration starts `ConnectWithRetry(addr, key, name, 10s, 1s, connectStop)` (outbound) and selects between it and `incomingCh` (inbound); `close(connectStop)` cancels the loser. The listener stays up across reconnects.
- **`OnFilePull` wired per connection (2026-09-28, `0213a5d`)** -- when `cfg.FileTransferEnabled()`, `main.go` builds a `network.FilePuller` for `cfg.Host:cfg.ClipboardPort()` (key, name, the connection's `MachineID`, `fileDialTimeout`) and sets `clipMgr.OnFilePull` to pull into `clipMgr.HandleFileChannel(r, cfg.MaxFileSize)`, so Windows->Linux files no longer depend on Windows dialing back.
- **File channel uses the clipboard port, not the control port (v0.6.1)** -- `FileSender.Addr` and `ListenFileChannel` use `cfg.ClipboardPort()`; addresses are built with `net.JoinHostPort` (IPv6-safe, v0.6.3).
- **`isWayland()` fails toward Wayland** -- env vars alone are unreliable (a `--user` service can start before `WAYLAND_DISPLAY` is imported), so it also globs `XDG_RUNTIME_DIR/wayland-[0-9]*`. Failing toward Wayland is safe: a portal error just disables capture, whereas the X11 path can grab input and lock the session. See [wayland-x11-dual-path](../concepts/wayland-x11-dual-path.md).
- **`ReleaseHeldKeys()` after `ReceiveLoop` returns** -- a dropped link must not strand a modifier down (see [release-held-state-on-transition](../concepts/release-held-state-on-transition.md)).
- **Cleanup order**: stop capture (prevents in-flight `SendPacket` after `conn.Close()`), then clipboard (`clipMgr.Stop()` waits on its WaitGroup), then close conn.

## Gotchas [coverage: high -- 4 sources]
- `OnActivated`/`OnReclaimed` (`cap.SetActive(true)`, recenter before release) and `ShouldReclaim`/`ShouldActivate` are wired **only** on the X11 branch; on Wayland the portal releases the cursor itself, so `cap.OnActivated = clipMgr.HandleActivation` is set directly. The old `xdotool mousemove` closures are gone; `xdotool` now only recenters.
- Wayland capture with `edges = none` logs and skips capture entirely.
- The service must start under `graphical-session.target` (not `default.target`) so `WAYLAND_DISPLAY` is imported before `isWayland()` runs. See [infrastructure](infrastructure.md).
- The virtual-mouse setup error prints the `usermod -aG input` hint twice (numbered step 5 and a trailing line); cosmetic.
- Config failure prints a template and exits 1; listener bind failure suggests another mwb instance is running.

## Sources
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [cmd/mwb/gui.go](../../cmd/mwb/gui.go)
- [docs/architecture.md](../../docs/architecture.md)
- [README.md](../../README.md)
- [CHANGELOG.md](../../CHANGELOG.md)
