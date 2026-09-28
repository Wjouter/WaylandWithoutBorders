---
topic: clipboard
type: codebase
last_compiled: 2026-09-28
source_count: 11
status: active
---

# clipboard

## Purpose [coverage: high -- 7 sources]
`internal/clipboard` syncs the Linux clipboard with Windows in both directions. Text and images (up to 1 MB compressed) travel in-band on the control socket (:15101) as `ClipboardText`/`ClipboardImage` chunks ending in `ClipboardDataEnd`. Files and oversized text/images use MWB's separate file channel on the clipboard port (:15100); the wire framing and safe write logic live in [filetransfer](filetransfer.md), the socket plumbing in [network](network.md) (`filelisten.go`, `filesend.go`). This package owns the Linux-side clipboard glue: reading/writing via `wl-clipboard` (Wayland) or `xclip`/`xsel` (X11), change detection, echo suppression, and the deferred Windows->Linux pull.

## Architecture [coverage: high -- 6 sources]
Key files (all `//go:build linux`):
- [clipboard_linux.go](../../internal/clipboard/clipboard_linux.go) -- `Manager`: `pollClipboard` (1s ticker), `sendText`/`sendImage` (chunked, under `sendMu`), `handleChunk`/`handleEnd`, `handleRemoteData`, `HandleFileChannelPayload` (inline text/image arriving over the file channel), and the deferred-pull state machine `rememberRemoteClipboard` / `HandleActivation` / `clearPendingRemoteClipboard`.
- [files_linux.go](../../internal/clipboard/files_linux.go) -- outbound detection: `getLocalFileClipboard` (lists targets, picks `x-special/gnome-copied-files` over `text/uri-list` via `clipboardFileTarget`), `parseFileURIs` (skips `copy`/`cut`/`#` lines, keeps `file://` only, percent-decodes).
- [remote_files_linux.go](../../internal/clipboard/remote_files_linux.go) -- inbound Windows->Linux files: `HandleFileChannel`, staging (`defaultStageRoot`, `newStageDir`, `removeOtherStages`, `removeStage`), and `setLocalFileClipboard` with `preferredFileClipboardTarget` / `fileClipboardPayload`.

Poll order per tick: skip if `justSet` < 3s -> file selection (only when `OnFileCopy != nil`, checked first because file managers also offer `text/plain` with the path) -> image (`image/png`) -> text (with a 150 ms re-read to confirm the selection is stable).

Deferred inbound flow: Windows sends a `Clipboard` beat -> `rememberRemoteClipboard` stores `pendingPull`/`pendingAt` -> when the cursor lands on Linux (`HandleActivation`, wired in `cmd/mwb/main.go` as `handler.OnBecameActive`, and to capturer `OnActivated`) within `remoteClipboardTimeout` (30s) it first **dials out**: when `OnFilePull` is set (file transfer enabled) a tracked goroutine runs `network.FilePuller.Pull` against PowerToys' clipboard port (:15100) with a `Clipboard` header and feeds the stream to `Manager.HandleFileChannel`. Only if the pull errors does it log a warning and fall back to `askRemoteClipboard` (`ClipboardAsk` -> PowerToys dials back to :15100 -> `ListenFileChannel` -> `onFile` -> `HandleFileChannel`). With `OnFilePull == nil` it goes straight to the ask.

## Talks To [coverage: high -- 6 sources]
- **[filetransfer](filetransfer.md)** (in-process) -- `HandleFileChannel` calls `filetransfer.Receive` into a stage dir; `Result.Inline` goes to `HandleFileChannelPayload`.
- **[network](network.md)** (in-process) -- `Conn.SendPackets`/`SendPacket` for text, image and `ClipboardAsk`; `Handler` routes inbound clipboard packets to `HandlePacket`; `network.FileSender` is what `OnFileCopy` calls; `ListenFileChannel` feeds `HandleFileChannel`.
- **[protocol](protocol.md)** (in-process) -- packet types `ClipboardText/Image/DataEnd/Ask/Push`, `Clipboard`, `PostActionOther`.
- **[entrypoint](entrypoint.md)** -- `cmd/mwb/main.go` builds the `Manager`, sets `OnFileCopy`, stores it in `activeClip`.
- **`wl-copy`/`wl-paste`, `xclip`, `xsel`** (subprocess, 5s `execTimeout`).
- **File managers** -- consume `x-special/gnome-copied-files` (Nautilus family) or `text/uri-list`.

## API Surface [coverage: high -- 5 sources]
- `NewManager(conn *network.Conn, display string) *Manager`; `Start()` (baselines via `seedLocalClipboardHash`, then polls), `Stop()`.
- `HandlePacket(pkt)` -- `ClipboardText/Image` (also clears pending pull), `ClipboardDataEnd`, `Clipboard` (beat), `ClipboardAsk` (replies with `sendClipboard`).
- `HandleActivation()` -- pull a pending remote clipboard (dial-out via `OnFilePull`, ask-and-wait fallback).
- `OnFilePull func() error` -- optional field set by `cmd/mwb/main.go` when `file_transfer` is enabled; nil keeps ask-only behavior. `OnFileCopy` is the outbound counterpart.
- `HandleFileChannel(r io.Reader, maxSize int64) (*filetransfer.Result, error)`; `HandleFileChannelPayload(name, data)`.
- Public field `OnFileCopy func(paths []string)` -- nil disables file sending (and file detection).
- Internal, tested: `clipTextPayload`, `extractClipboardText`, `htmlToText`, `rtfToText`, `deflateCompress/Decompress(Limit)`, `parseFileURIs`, `clipboardFileTarget`, `fileClipboardPayload`.

## Data [coverage: high -- 6 sources]
- `Manager` fields: `sendMu` (serialises send sequences), `mu` (guards `lastHash`, `justSet`, `recvBuf`, `receiving`, `recvIsImage`, `pendingPull`, `pendingAt`), `fileMu` (serialises inbound file staging), `stageRoot`, `setFileClipboard func(string) error` (injectable for tests), `wg`, `stopCh`.
- Limits: `dataSize=48` per packet, `maxInlineSize=1 MiB` compressed, `maxRecvBuf=2 MiB`, `maxDecompressedSize=64 MiB`, `pollInterval=1s`, `remoteClipboardTimeout=30s`.
- Hash keys in `lastHash`: `"<len>:<first 100 chars>"` (text), `"img:<len>"`, `"file:<paths joined by NUL>"`, and `"file:<staged path>"` after a received file.
- Text payload: `"TXT"+text+SEP` [+ `RTF`/`HTM` sections] joined by `{4CFF57F7-BEDD-43d5-AE8F-27A61E886F2F}`, UTF-16LE, Deflate.
- Staging: `os.UserCacheDir()/mwb/clipboard` (i.e. `$XDG_CACHE_HOME/mwb/clipboard`), fallback `$TMP/mwb-<uid>/clipboard`; root `0700`, per-transfer dir `item-*` via `os.MkdirTemp`. Payload: GNOME `"copy\n<file-uri>"` (no trailing newline) or `"<file-uri>\r\n"` for `text/uri-list`. GNOME target chosen when `XDG_CURRENT_DESKTOP` contains gnome/unity/cinnamon/mate.

## Key Decisions [coverage: high -- 6 sources]
- **Reconnect baselines the local clipboard (0.6.1, 2026-08-01)** -- `seedLocalClipboardHash` on `Start()` so a stale Linux file/image/text selection is not pushed to Windows after reconnect.
- **Deferred Windows->Linux pull (0.6.1, 2026-08-01)** -- mirrors PowerToys: remember the `Clipboard` beat 30s, send `ClipboardAsk` only on cursor activation (`MachineSwitched`, `NextMachine`, or the capturer's virtual-edge return all fire `HandleActivation`). Avoids downloading every Windows copy.
- **Private cache staging instead of Downloads (0.6.1, 2026-08-01)** -- 0.6.0 (2026-07-31) wrote to `~/Downloads/mwb`; now received files live under `$XDG_CACHE_HOME/mwb/clipboard` and are published as a file clipboard selection, so the destination is created only on Ctrl+V. Only the newest `item-*` dir is kept (`removeOtherStages` runs after a successful publish, so a failed transfer never breaks the previous item).
- **Pull by dialing out, ask as fallback (2026-09-28, `0213a5d`)** -- the ask-only flow needs PowerToys to open a connection back to Linux; when Linux dialed the control link outbound (e.g. over Tailscale) Windows has no route and the transfer silently never happened. `HandleActivation` now dials PowerToys' clipboard port like MWB's own `GetRemoteClipboard`; `ClipboardAsk` remains as the fallback.
- **Wire `OnFileCopy` (0.6.1)** -- 0.6.0 shipped detection and sending but nothing assigned the callback, so copied files went as text.
- **Files checked before text/image** in the poll loop -- file managers also offer the path as `text/plain`.
- **Trailing separator frames the text** -- outbound text is `"TXT" + text + SEP`; without it .NET's `DeflateStream` replay bytes get appended to pasted text.
- **`wl-copy --type text/plain`** -- otherwise `xdg-mime` guessing mislabels code-like text and some apps paste nothing.
- **Inbound parse prefers TXT, then strips HTML, then RTF**; raw multi-format blob is never pasted.
- **Decompression cap** -- 64 MiB output limit against deflate bombs; recv buffer capped at 2 MiB.
- **Send serialization** -- see [serialized-crypto-writes](../concepts/serialized-crypto-writes.md). Display tool split: [wayland-x11-dual-path](../concepts/wayland-x11-dual-path.md).

## Gotchas [coverage: high -- 7 sources]
- Echo suppression needs both `justSet` (3s window) and `lastHash`; `handleImageClipboard` and `HandleFileChannel` set both, or the item re-sends to Windows.
- `setLocalFileClipboard` must use `cmd.Run()`, not `Output`/`CombinedOutput`: `xclip`/`wl-copy` fork a selection owner that keeps inherited pipes open, so waiting for EOF turns success into a timeout.
- Nautilus rejects a trailing newline in `x-special/gnome-copied-files` (it becomes an empty URI); other targets use `\r\n`.
- On Wayland `xclip` only sees a stale XWayland selection; target listing and reads use `wl-paste --list-types` / `--type`.
- `getLocalFileClipboard` runs only when `OnFileCopy` is set, i.e. `file_transfer` enabled; multi-file selections are skipped by `FileSender` (one file per copy).
- Inbound pull-type file channels are ignored (`main.go` warns `peer opened a pull file channel`); only `ClipboardPush` opens are handled.
- `HandleFileChannel` deletes its new stage dir on any error, including publish failure; peer refusal headers (`ErrPeerRejected`) leave the clipboard untouched.
- Send goroutines must be tracked in `wg` and stopped with the connection; `FileSender`'s 60s idle write deadline exists because `Stop` waits on `wg` and the reconnect loop waits on `Stop`.
- Missing `wl-clipboard`/`xclip` = silent no-sync. `-no-clipboard`/`clipboard=false` means the client never touches the local clipboard.
- Tests: `remote_files_linux_test.go` (`TestHandleFileChannelKeepsOnlyNewestClipboardItem`, `...PublishFailureLeavesNoNewFile`), `clipboard_linux_test.go` (`TestClipboardBeatWaitsForActivationBeforeRequest` plus new tests for the pull-then-fallback path in `HandleActivation`).

## Sources
- [internal/clipboard/clipboard_linux.go](../../internal/clipboard/clipboard_linux.go)
- [internal/clipboard/files_linux.go](../../internal/clipboard/files_linux.go)
- [internal/clipboard/remote_files_linux.go](../../internal/clipboard/remote_files_linux.go)
- [internal/clipboard/clipboard_linux_test.go](../../internal/clipboard/clipboard_linux_test.go)
- [internal/clipboard/remote_files_linux_test.go](../../internal/clipboard/remote_files_linux_test.go)
- [internal/clipboard/files_linux_test.go](../../internal/clipboard/files_linux_test.go)
- [internal/network/filelisten.go](../../internal/network/filelisten.go)
- [internal/network/filesend.go](../../internal/network/filesend.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [docs/file-transfer.md](../../docs/file-transfer.md)
- [CHANGELOG.md](../../CHANGELOG.md)
