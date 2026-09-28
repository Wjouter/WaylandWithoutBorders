---
topic: config
type: codebase
last_compiled: 2026-09-28
source_count: 8
status: active
---

# config

## Purpose [coverage: high -- 6 sources]
`internal/config` loads and saves the TOML configuration at `~/.config/mwb/config.toml`, applies defaults, validates the two required fields (`host`, `key`), and tightens file permissions because the file holds the plaintext security key. It is the single source of truth for every tunable, consumed by the entrypoint and written back by the GUI.

## Architecture [coverage: high -- 5 sources]
One file, [config.go](../../internal/config/config.go): the `Config` struct (BurntSushi/toml tags), `Load(path)` (decode, validate, defaults, chmod, short-key warning), `Save(path, cfg)` (creates parent dirs, writes mode 0600), and accessor methods that resolve "unset" pointers: `MessagePort()`, `ClipboardPort()`, `EnabledEdges()`, `ClipboardEnabled()`, `FileTransferEnabled()`, `LegacyCryptoEnabled()`, plus the deprecated `FileDirectory()`. Tests in [config_test.go](../../internal/config/config_test.go) cover defaults, permission tightening, save round trip, and `legacy_crypto`.

## Talks To [coverage: high -- 6 sources]
- **[entrypoint](entrypoint.md)** (in-process) -- [cmd/mwb/main.go](../../cmd/mwb/main.go) calls `Load`; passes `LegacyCryptoEnabled()` to `network.SetLegacyCrypto` (logs a warning when set), gates `FileTransferEnabled()`, and feeds `MaxFileSize` to `filetransfer.EffectiveMaxSize` and the outbound file sender.
- **[config-gui](config-gui.md)** (in-process) -- reads/writes via `Load`/`Save`; decodes TOML directly for its tolerant GET path.
- **[network](network.md)** -- `MessagePort()` (control) and `ClipboardPort()` (file/clipboard listener and dial) supply ports; `legacy_crypto` selects the [protocol](protocol.md) stream scheme.
- **[filetransfer](filetransfer.md)** -- `file_transfer` and `max_file_size` control the channel and its size cap; see [file-transfer.md](../../docs/file-transfer.md).
- **[selfupdate](selfupdate.md)** -- independent; it does not read `config.toml`.

## API Surface [coverage: high -- 4 sources]
- `Load(path string) (*Config, error)`; `Save(path string, cfg *Config) error`.
- Methods: `MessagePort() int` (= `Port+1`), `ClipboardPort() int` (= `Port`), `EnabledEdges() []string`, `ClipboardEnabled() bool`, `FileTransferEnabled() bool`, `LegacyCryptoEnabled() bool`, `FileDirectory() string` (deprecated).
- TOML keys (README table): `host`, `key` (required); `name` (default hostname, truncated to 15); `port` (default 15100); `edge` (X11, default `left`); `edges` / `switch_modifier` (Wayland); `bidirectional`; `clipboard` (`*bool`); `file_transfer` (`*bool`, default enabled); `legacy_crypto` (`*bool`, default false); `file_dir` (deprecated, ignored); `max_file_size` (int64 bytes, 0 = MWB's 100 MB = 104857600); `keyboard_layout` (default `auto`); `accel_multiplier` (default 2.0); `inbound_multiplier` (default 1.0).

## Data [coverage: high -- 4 sources]
Owns the on-disk `config.toml`, written with mode 0600. Tri-state `*bool` fields (`Clipboard`, `FileTransfer`, `LegacyCrypto`) distinguish unset from explicit false: `Clipboard`/`FileTransfer` unset means enabled, `LegacyCrypto` unset means the current (>= 0.101) scheme. `AccelMultiplier`/`InboundMultiplier` treat `<= 0` as unset. `MaxFileSize == 0` defers to `filetransfer.EffectiveMaxSize`.

## Key Decisions [coverage: high -- 6 sources]
- **2026-09-15 (0.6.3) -- `legacy_crypto`.** Opt-in flag for Windows peers on PowerToys 0.100.2 or older (fixed salt/IV, 50,000 PBKDF2 iterations); default is the 0.101+ scheme. The CHANGELOG says to set it before upgrading such a peer; existing security keys remain valid. See [protocol](protocol.md).
- **2026-08-01 (0.6.1) -- `ClipboardPort()` = base port.** MWB runs `skMessageServer` on `TcpPort+1` and `skClipboardServer` on `TcpPort`; file channels must dial/listen on the base port, not `MessagePort()`. 0.6.0 used one port for both and every file copy silently failed.
- **2026-07-31 (0.6.0) -- `file_transfer`, `file_dir`, `max_file_size`.** `file_dir` was later demoted to a deprecated, ignored key (files stage under `$XDG_CACHE_HOME/mwb/clipboard` and appear only on paste); it stays in the struct only so old configs still decode. `FileDirectory()` remains (default `~/Downloads/mwb`) but is unused by transfers. The 100 MB default mirrors MWB's `MAX_CLIPBOARD_FILE_SIZE_CAN_BE_SENT`.
- **2026-07-10 -- config permissions.** `Load` chmods the file to 0600 when group/world accessible, `Save` creates it 0600, and keys shorter than 12 chars log a warning (commit 3659669).
- **Message port = base port + 1** -- MWB uses :15100 (files) and :15101 (input); config stores only the base.
- **`bidirectional` in config** so the GUI/systemd can enable it without CLI flags; `main.go` OR-s it with `-bidi`.
- **`Edges`/`SwitchModifier` are Wayland-only**, `Edge` is X11-only; `EnabledEdges()` resolves unset -> all four, `["none"]`/`["off"]` -> nil (disabled), unknown entries dropped.

## Gotchas [coverage: high -- 5 sources]
- `Load` rejects blank `host`/`key`; the GUI therefore decodes TOML directly for its GET so a partial config still renders.
- `Name` over 15 chars is silently truncated to fit the MWB machine-name field.
- `legacy_crypto` must match the Windows peer exactly: a mismatch fails at the first encrypted read/handshake with no explicit "wrong crypto version" error.
- `file_transfer = true` does nothing useful with `clipboard = false`; clipboard events trigger transfers in both directions (README).
- `Save` re-encodes the whole struct, so deprecated `file_dir` and unset pointer fields round-trip as-is; pointer fields left nil are omitted.
- `max_file_size` above 100 MB is accepted but a stock Windows peer neither sends nor accepts more.

## Sources
- [internal/config/config.go](../../internal/config/config.go)
- [internal/config/config_test.go](../../internal/config/config_test.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [README.md](../../README.md)
- [CHANGELOG.md](../../CHANGELOG.md)
- [docs/architecture.md](../../docs/architecture.md)
- [docs/file-transfer.md](../../docs/file-transfer.md)
- [internal/network/client.go](../../internal/network/client.go)
