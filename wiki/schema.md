# mwb-linux Wiki Schema

The source of truth for wiki structure. Edit this between compiles to rename,
merge, or re-scope topics/concepts; the compiler respects your changes.

## Topics

| Slug | Description |
|------|-------------|
| `protocol` | MWB wire format: packet types, marshalling, AES-256-CBC crypto, key derivation |
| `network` | TCP connection, handshake, heartbeats, receive loop, inbound input dispatch |
| `input` | uinput/CoreGraphics virtual devices + Windows-VK <-> OS keycode mapping and layouts |
| `capture` | Outbound edge detection + input forwarding; X11 (persistent xgb pointer + EVIOCGRAB isolation) and Wayland (portal+libei) drivers |
| `clipboard` | Text/image sync (in-band :15101) + Linux file-clipboard staging (deferred pull), via wl-clipboard/xclip |
| `config` | TOML config load/save, defaults, validation |
| `entrypoint` | `cmd/mwb/main.go` — flags, device creation, connection race, reconnect loop, driver selection |
| `config-gui` | `mwb gui` local web UI for config editing + systemd service control |
| `filetransfer` | `internal/filetransfer`: file-channel header framing, block-aligned send/receive, safe destination names, zero-byte error-header rejection |
| `selfupdate` | `internal/selfupdate`: release download/verify/replace with versioned backup; dormant since `mwb update` was disabled in this fork |
| `infrastructure` | Makefile, systemd unit, udev/libinput rules, Debian packaging, CI |

## Concepts

| Slug | Connects | Description |
|------|----------|-------------|
| `serialized-crypto-writes` | network, clipboard, capture, protocol, filetransfer | CBC is stateful/non-thread-safe; a mutex serializes all sends |
| `release-held-state-on-transition` | input, network, capture, entrypoint | Lift held keys/buttons/devices/goroutines at every handoff |
| `wayland-x11-dual-path` | capture, clipboard, entrypoint, infrastructure | Build tags + session detection + subprocess selection; X11 baseline, Wayland opt-in |

## Naming Conventions
- Topic slugs mirror `internal/<pkg>` names; `entrypoint`/`config-gui` cover `cmd/mwb`; `infrastructure` is cross-cutting build/deploy.
- Concept slugs are kebab-case noun phrases describing a recurring invariant or pattern.

## Evolution Log
- 2026-07-14: Initial schema generated from 9 topics, 3 concepts.
- 2026-09-28: Added `filetransfer` -- file logic moved out of `clipboard` into its own package (0.6.0-0.6.2).
- 2026-09-28: Added `selfupdate` -- new package; `mwb update` disabled in bffa8c3 but package retained.
