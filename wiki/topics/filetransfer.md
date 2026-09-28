---
topic: filetransfer
type: codebase
last_compiled: 2026-09-28
source_count: 14
status: active
---

# filetransfer

## Purpose [coverage: high -- 8 sources]
`internal/filetransfer` implements the framing and safe read/write of MWB's file copy channel. It operates only on an already-decrypted stream: it parses/encodes the 1024-byte `<size>*<name>` header, moves the body in whole AES blocks, sanitises peer-supplied names, picks a non-colliding destination, and writes atomically. Crypto setup, the raw 64-byte channel DATA header, and TCP listening/dialing belong to [network](network.md); staging the result onto the Linux clipboard belongs to [clipboard](clipboard.md). Scope matches PowerToys: one regular file per copy, 100 MB default cap, no folders (zip first).

## Architecture [coverage: high -- 7 sources]
- [filetransfer.go](../../internal/filetransfer/filetransfer.go) -- wire types and constants: `HeaderSize = 1024`, `DefaultMaxSize = 100 MiB`, `Header{Size, Name}`, `EncodeHeader`/`ParseHeader`, `IsInlinePayload`, `peerTransferError`, sentinel errors.
- [stream.go](../../internal/filetransfer/stream.go) -- `Receive`, `Send`, `Sendable`, `Result`, `EffectiveMaxSize`, plus the `limitedBuffer` used for inline payloads.
- [align.go](../../internal/filetransfer/align.go) -- `alignedLen`, `writeAligned`, `readAligned` (16-byte `blockSize`, 64 KiB `copyBufSize`).
- [dest.go](../../internal/filetransfer/dest.go) -- `SafeName` and `DestPath` (collision-free path inside the dir).
- [space_linux.go](../../internal/filetransfer/space_linux.go) -- `checkFreeSpace` via `syscall.Statfs`, 64 MiB reserve.
- [notify.go](../../internal/filetransfer/notify.go) -- `Notify(*Result)` shells out to `notify-send` (5s timeout, absence tolerated).

Wire layout after the channel handshake: 1024-byte UTF-16LE header `"<size>*<name>"` (NUL padded), then exactly `size` body bytes zero-padded up to a 16-byte block boundary.

Receive flow (`Receive(r, dir, maxSize)`): read 1024 bytes -> `ParseHeader` (cap check) -> `peerTransferError` -> if `IsInlinePayload` (name starts `text`/`image`, case-insensitive) read into memory and return `Result.Inline` -> else `SafeName` -> `DestPath` (creates dir) -> `checkFreeSpace` -> open `<final>.part` with `O_EXCL`, mode `0600` -> `readAligned` -> verify `written == hdr.Size` -> `os.Rename` to final. Any failure removes the `.part`.

## Talks To [coverage: high -- 5 sources]
- **[clipboard](clipboard.md)** -- `Manager.HandleFileChannel` calls `filetransfer.Receive` into a private staging dir; `Result.Inline` is routed to `HandleFileChannelPayload`.
- **[network](network.md)** -- `FileSender.Send` calls `Sendable` (pre-dial gate) then `filetransfer.Send` through an `idleWriter`; `ListenFileChannel`/`DialFile` supply the decrypted `c.Reader()` / encrypted `conn.enc`. `FilePuller.Pull` (2026-09-28) dials out and passes `conn.Reader()` to `clipboard.Manager.HandleFileChannel`, which calls `filetransfer.Receive` -- the same receive path as an inbound connect-back.
- **[protocol](protocol.md)** (indirectly) -- the AES-CBC `EncryptWriter`/`DecryptReader` semantics (whole blocks only) are why `align.go` exists.
- **`cmd/mwb/main.go`** -- calls `filetransfer.EffectiveMaxSize(cfg.MaxFileSize)` for logging; wires the `InboundFile` callback.
- **`notify-send`** (subprocess, optional) and the kernel `statfs`.

## API Surface [coverage: high -- 5 sources]
- `Receive(r io.Reader, dir string, maxSize int64) (*Result, error)`; `Result{Path, Name, Size, Inline}`.
- `Send(w io.Writer, path string, maxSize int64) error`; `Sendable(path, maxSize) (int64, error)`.
- `EncodeHeader(Header) ([]byte, error)`, `ParseHeader(buf, maxSize) (Header, error)`, `IsInlinePayload(name) bool`.
- `SafeName(raw) (string, error)`, `DestPath(dir, safeName) (string, error)`.
- `EffectiveMaxSize(configured int64) int64`, `Notify(*Result)`.
- Errors: `ErrHeaderTooShort`, `ErrHeaderMalformed`, `ErrSizeRejected`, `ErrShortBody`, `ErrPeerRejected`, `ErrUnsafeName`.

## Data [coverage: high -- 5 sources]
- Constants: `HeaderSize=1024`, `DefaultMaxSize=100*1024*1024`, `separator="*"`, `blockSize=16`, `copyBufSize=64*1024`, `maxCollisionAttempts=1000`, `freeSpaceReserve=64 MiB`, `inlineInitialCap=32 KiB`, `notifyTimeout=5s`.
- Header name is UTF-16LE; max encoded length is `HeaderSize-2` bytes (name must leave room for NUL padding).
- Config (see [config](config.md)): `file_transfer` (nil = enabled), `max_file_size` (0 = 100 MB), `file_dir` (legacy, ignored).
- PowerToys status headers recognised as zero-byte refusals by name suffix: `" - File too big (greater than 100MB), please drag and drop the file instead!"`, `" - Folder is not supported, zip it first!"`, `" not found!"`.
- `.part` files are `0600`; destination dir created `0755` by `DestPath`.

## Key Decisions [coverage: high -- 6 sources]
- **Zero-byte PowerToys error headers rejected (0.6.2, 2026-08-03)** -- `peerTransferError` returns `ErrPeerRejected` only when `Size == 0` and the name ends in a known status suffix, so empty files still round-trip and error sentences never become clipboard items.
- **Package split out of `internal/clipboard` (since the 2026-07-14 compile; package first committed 2026-07-30, shipped in 0.6.0)** -- framing/safety moved from `clipboard/filetransfer_linux.go` here so it is testable without a socket; the clipboard package keeps only local-clipboard glue.
- **Outbound gated before dialing (0.6.1, 2026-08-01)** -- `Sendable` is exported separately from `Send` so copying a folder never opens a file channel the peer sees abandoned. `Send` re-stats anyway; the gate is not a guarantee.
- **Files go through private staging, not Downloads (0.6.1)** -- 0.6.0 (2026-07-31) wrote to `~/Downloads/mwb`; 0.6.1 replaced this with clipboard staging (see [clipboard](clipboard.md)). `file_dir` is now compatibility-only.
- **Whole-block transport (0.6.0)** -- the CBC stream has no padding scheme, so `writeAligned` zero-fills the tail and `readAligned` keeps only the declared bytes.
- **Never trust declared size** -- inline buffers grow from real bytes (`limitedBuffer`, starts at 32 KiB), the header size is bounded by `maxSize`, and `Send` bounds the copy by the announced size so a growing file cannot desync the peer.
- **Hostile-name handling** -- `SafeName` normalises `\` to `/`, strips a drive prefix, takes `filepath.Base(filepath.Clean("/"+name))`, rejects `""`/`.`/`..`/NUL, and prefixes a leading dot with `_`. `DestPath` uses `EvalSymlinks` on the dir, `Lstat` (dangling symlinks count as taken), and appends ` (n)` before the extension.

## Gotchas [coverage: high -- 6 sources]
- Only the first `*` in the header is the separator; `*` is legal in Linux filenames.
- `readAligned` maps EOF/`ErrUnexpectedEOF` to `ErrShortBody`; `readFull` (header) maps them to `ErrHeaderTooShort`. Callers can tell truncation from transport failure.
- `checkFreeSpace` fails open if `Statfs` errors, and it must run after `DestPath` (which creates the dir) or the first transfer skips the check.
- The `text`/`image` prefix test in `IsInlinePayload` means a real file named e.g. `textbook.pdf` is treated as an inline clipboard payload. This mirrors MWB and is not fixed here.
- `Notify` is exported but has no callers in the repo (`HandleFileChannel` does not call it; staged files are pasted, not announced); do not assume a desktop notification fires.
- Tests: `filetransfer_test.go` covers `TestAlignedRoundTrip_AllTailLengths`, `TestReceive_UnderDeclaredSizeCannotOverrun`, `TestReceive_InlineAllocationFollowsRealData`, `TestDestPath_TreatsSymlinkAsOccupied`, `TestReceive_AllowsLegitimateEmptyFile`.
- Related concept: [serialized-crypto-writes](../concepts/serialized-crypto-writes.md) (the file channel has its own `EncryptWriter`; it is not the control-stream writer).

## Sources
- [internal/filetransfer/filetransfer.go](../../internal/filetransfer/filetransfer.go)
- [internal/filetransfer/stream.go](../../internal/filetransfer/stream.go)
- [internal/filetransfer/align.go](../../internal/filetransfer/align.go)
- [internal/filetransfer/dest.go](../../internal/filetransfer/dest.go)
- [internal/filetransfer/space_linux.go](../../internal/filetransfer/space_linux.go)
- [internal/filetransfer/notify.go](../../internal/filetransfer/notify.go)
- [internal/filetransfer/filetransfer_test.go](../../internal/filetransfer/filetransfer_test.go)
- [internal/network/filesend.go](../../internal/network/filesend.go)
- [internal/network/filelisten.go](../../internal/network/filelisten.go)
- [internal/clipboard/remote_files_linux.go](../../internal/clipboard/remote_files_linux.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [docs/file-transfer.md](../../docs/file-transfer.md)
- [CHANGELOG.md](../../CHANGELOG.md)
- [README.md](../../README.md)
