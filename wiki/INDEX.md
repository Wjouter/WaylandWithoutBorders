# mwb-linux Knowledge Base

Last compiled: 2026-09-28
Total topics: 11 | Total sources: 67

## Topics

| Topic | Also Known As | Sources | Last Updated | Status |
|-------|--------------|---------|-------------|--------|
| [protocol](topics/protocol.md) | wire format, packets, AES, CBC, crypto, PBKDF2, magic number | 12 | 2026-09-28 | active |
| [network](topics/network.md) | connection, handshake, heartbeat, receive loop, Conn, Handler | 16 | 2026-09-28 | active |
| [input](topics/input.md) | uinput, virtual keyboard/mouse, keymap, VK codes, keyboard layout, CoreGraphics | 9 | 2026-07-14 | active |
| [capture](topics/capture.md) | edge detection, bidirectional, EVIOCGRAB, xdotool, InputCapture portal, libei, EI | 13 | 2026-09-28 | active |
| [clipboard](topics/clipboard.md) | copy/paste, file transfer, wl-clipboard, xclip, RTF/HTML | 11 | 2026-09-28 | active |
| [config](topics/config.md) | config.toml, settings, TOML, defaults | 8 | 2026-09-28 | active |
| [entrypoint](topics/entrypoint.md) | main.go, CLI, reconnect loop, driver selection, isWayland | 5 | 2026-09-28 | active |
| [config-gui](topics/config-gui.md) | mwb gui, web UI, systemctl control | 3 | 2026-07-14 | active |
| [filetransfer](topics/filetransfer.md) | file channel, file copy, DATA header, block alignment, :15100 | 14 | 2026-09-28 | active |
| [selfupdate](topics/selfupdate.md) | mwb update, self-update, upgrade, backup, --restart | 7 | 2026-09-28 | active |
| [infrastructure](topics/infrastructure.md) | Makefile, systemd, service, udev, Debian, packaging, CI | 10 | 2026-09-28 | active |

## Concepts

| Concept | Connects | Last Updated |
|---------|----------|-------------|
| [serialized-crypto-writes](concepts/serialized-crypto-writes.md) | network, clipboard, capture, protocol, filetransfer | 2026-09-28 |
| [release-held-state-on-transition](concepts/release-held-state-on-transition.md) | input, network, capture, entrypoint | 2026-09-28 |
| [wayland-x11-dual-path](concepts/wayland-x11-dual-path.md) | capture, clipboard, entrypoint, infrastructure | 2026-09-28 |

## Recent Changes
- 2026-09-28: Incremental update for `0213a5d` (Windows->Linux file pull now dials out via `network.FilePuller`, `ClipboardAsk` kept as fallback). Touched clipboard, network, entrypoint, filetransfer.
- 2026-09-28: Incremental recompile after upstream v0.6.3 merge. Recompiled protocol, network, capture, clipboard, config, entrypoint, infrastructure; added filetransfer and selfupdate; input and config-gui unchanged (input.md only had a stale docs link fixed). Concepts updated.
- 2026-07-14: Initial compilation — 9 topics, 3 concepts from 30 source files.
