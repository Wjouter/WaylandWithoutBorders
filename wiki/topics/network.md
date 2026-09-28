---
topic: network
type: codebase
last_compiled: 2026-09-28
source_count: 16
status: active
---

# network

## Purpose [coverage: high -- 8 sources]
`internal/network` owns every live socket to the Windows/PowerToys peer. It runs two channels: the encrypted **control channel** on the message port (base+1, normally :15101) that carries input, heartbeats and clipboard packets, and the **file channel** on the clipboard/base port (normally :15100) that carries raw file bytes. For each it dials or accepts the TCP link, opens the AES-CBC streams (current per-connection-salt scheme or pre-0.101 `legacy_crypto`), exchanges IV blocks, runs the handshake, keeps the link alive, and dispatches inbound packets into input injection. It is the glue between the wire format ([protocol](protocol.md)) and the virtual devices ([input](input.md)), and the transport for [clipboard](clipboard.md) and [filetransfer](filetransfer.md).

## Architecture [coverage: high -- 9 sources]
Key files:
- [client.go](../../internal/network/client.go) -- `Conn`, stream setup, handshake, inbound/outbound connect, peer allowlist, packet send/recv.
  - `newSecureStream` sets TCP options (NoDelay, keepalive 10s, 320 KB buffers), then opens the **send half first, receive half second** (`newEncryptWriter` then `newDecryptReader`), exchanging 16-byte random IV blocks. Stops before the handshake because the file channel diverges there. `SetLegacyCrypto` (an `atomic.Bool`) picks the scheme.
  - `setupConn` = `newSecureStream` + `finishControlSetup` (10x `Handshake`, verify inverted `HandshakeAck`, initial `HeartbeatEx` with Des=`IDAll`, clear deadline). Used by `Connect`.
  - `ConnectWithRetry` / `connectWithRetry` -- goroutine that redials every `retryDelay` until success or `stop` closes; unbuffered result channel so a losing outbound conn is closed, not leaked.
  - `ListenAndAccept` -- control listener with peer allowlist (`resolveAllowedPeer`, `isAllowedPeer`, `isLocalNetwork`), `maxPendingHandshakes = 4` semaphore, and a first-packet branch: `Clipboard`/`ClipboardPush` routes to the `InboundFile` callback, anything else goes to `finishControlSetup(machineName, first)`.
  - `DialFile` -- outbound file channel; `sendChannelHeader` / `recvChannelHeader` handle the raw unstamped 64-byte header.
- [receiver.go](../../internal/network/receiver.go) -- `ReceiveLoop` and `startHeartbeat`. Answers `Hi`/Matrix-`Hi` with `Hello`, echoes heartbeats, returns nil on `ByeBye`/EOF, forwards everything else to `Handler.HandlePacket`. Heartbeat goroutine ticks every 5s and enforces liveness (below).
- [sendq_linux.go](../../internal/network/sendq_linux.go) / [sendq_other.go](../../internal/network/sendq_other.go) -- `outstandingSendBytes(net.Conn)`: `unix.IoctlGetInt(fd, TIOCOUTQ)` (SIOCOUTQ, the `ss` Send-Q value) on Linux; a `(0,false)` stub on other OSes so only receive-side liveness applies there.
- [filelisten.go](../../internal/network/filelisten.go) -- `ListenFileChannel` + `serveFileChannel`: accept loop on the clipboard port, same allowlist and `maxPendingHandshakes` budget as the control listener.
- [filesend.go](../../internal/network/filesend.go) -- `FileSender.Send` and `idleWriter` (60s per-write idle deadline).
- [handler.go](../../internal/network/handler.go) -- `Handler`: mouse/keyboard injection, activation/reclaim callbacks, clipboard routing, AltGr handling, held-key release.

Liveness has two independent checks in `startHeartbeat`: (1) `Conn.silentFor` -- no bytes read for `livenessTimeout` (15s) closes the conn; (2) `sendStallTracker.stalled` -- `outstandingSendBytes` non-zero and not draining for 15s closes the conn (peer stopped reading but keeps sending). A failed heartbeat send also closes it.

## Talks To [coverage: high -- 7 sources]
- **[protocol](protocol.md)** (in-process) -- `Packet` marshal/unmarshal, `StampPacket`/`ValidatePacket`/`ClearStamp`, `NewEncryptWriter`/`NewEncryptWriterWithHeader`, `NewDecryptReader`/`NewDecryptReaderWithHeader`, `DeriveKey`, `FixedIV`, `Get24BitHash`.
- **[input](input.md)** (in-process) -- `Handler` calls `MouseDevice`/`KeyboardDevice`; uses `input.BTN_*`, `KEY_*`, `VKToKeyCodeForLayout`.
- **[capture](capture.md)** (in-process) -- capture drivers call `Conn.SendPacket`/`SendPackets` to forward local input.
- **[clipboard](clipboard.md)** (in-process) -- `clipboard.Manager` wraps a `*Conn`, receives `Clipboard*` packets through `Handler.Clipboard`, sends multi-packet sequences via `SendPackets`, and its `OnFileCopy` drives `FileSender`; `OnBecameActive` triggers the deferred Windows clipboard pull.
- **[filetransfer](filetransfer.md)** (in-process) -- `filetransfer.Send`, `Sendable`, `Receive`, `EncodeHeader`, `DefaultMaxSize` operate on `Conn.Reader()`/`Writer()`.
- **[entrypoint](entrypoint.md)** (in-process) -- `cmd/mwb/main.go` calls `SetLegacyCrypto(cfg.LegacyCryptoEnabled())`, runs the outbound/inbound race, `ListenFileChannel`, and builds `FileSender`. Also see [config](config.md) for `host`, `legacy_crypto`, `file_transfer`, `max_file_size`.
- **PowerToys MWB** (TCP :15101 control, :15100 clipboard/file) -- the peer.

## API Surface [coverage: high -- 7 sources]
- `Connect(addr, key, name, timeout) (*Conn, error)`; `ConnectWithRetry(addr, key, name, timeout, retryDelay, stop) <-chan *Conn`.
- `ListenAndAccept(port, key, name, allowedHost, onFile InboundFile, stop) (chan *Conn, error)` -- `allowedHost` is the configured peer; resolves once at startup.
- `ListenFileChannel(port, key, name, allowedHost, activeMachineID func() uint32, onFile, stop) error` -- errors if `onFile` or `activeMachineID` is nil.
- `type InboundFile func(c *Conn, push bool)` -- `push` is true when the first packet was `ClipboardPush` (dialer sends), false for `Clipboard` (dialer asks). nil handler = file connections rejected.
- `DialFile(addr, key, name, machineID, timeout) (*Conn, error)` -- addr must be the **clipboard** port; caller closes via `conn.raw` (not `Close`).
- `FileSender{Addr, SecurityKey, MachineName, MachineID, MaxSize, DialTimeout}.Send(paths []string) error`.
- `FilePuller{Addr, SecurityKey, MachineName, MachineID, DialTimeout}.Pull(recv func(io.Reader) error) error` -- dials the peer's clipboard port with a `Clipboard` header and hands the decrypted `conn.Reader()` to `recv` (one payload, e.g. via `clipboard.Manager.HandleFileChannel`). Closes `conn.raw`, not `Close`. `DialFile` and `Pull` share the unexported `dialFileChannel(..., kind protocol.PackageType)`.
- `SetLegacyCrypto(bool)` -- call once before any connection.
- `(*Conn)`: `SendPacket`, `SendPackets`, `RecvPacket`, `Reader()`, `Writer()`, `Close()` (sends `ByeBye` first); exported fields `MachineID`, `RemoteID`, `LocalName`, `RemoteName`.
- `ReceiveLoop(conn, handler) error`.
- `Handler{Mouse, Keyboard, Clipboard, OnBecameActive, OnActivated, ShouldActivate, OnReclaimed, ShouldReclaim, ActivatedAt, InboundMultiplier, KeyboardLayout}` with `HandlePacket` and `ReleaseHeldKeys()`.
- Interfaces `MouseDevice` (MoveTo, ButtonDown/Up, Wheel, HWheel), `KeyboardDevice` (KeyDown, KeyUp, `ReleaseAll`), `ClipboardHandler`.

## Data [coverage: high -- 5 sources]
- `Conn`: `raw net.Conn`, `enc`/`dec` streams, `magic` (24-bit hash of the key), `MachineID` (random from the IV block, forced to 1 if 0 or 255), `nextID atomic.Int32` (wraps to 0 at `0x7FFFFF00` so IDs stay positive/non-zero), `sendMu`, `lastRecv atomic.Int64` (UnixNano, feeds `silentFor`).
- Package key cache (`keyMu`, `keyCache`): caches only the security-key magic (50k SHA-512 rounds) and, lazily, the legacy fixed-salt key. The current-scheme stream key is **not** cached because PowerToys picks a fresh PBKDF2 salt per stream. Cache resets when the key string changes.
- Constants: `handshakeTimeout` 10s, `peerResolutionTimeout` 3s, `maxPendingHandshakes` 4, `livenessTimeout` 15s, heartbeat tick 5s, control write deadline 500ms, `fileWriteIdleTimeout` 60s.
- `sendStallTracker{lastProgress, lastOutQ}`.
- `Handler` inbound cursor tracking: `inX/inY`, `lastInX/lastInY`, `inSeeded`, `inboundJumpThreshold` 4096 (0-65535 space); AltGr state `pendingCtrl`, `pendingCtrlCode`, `suppressCtrlUp`. Single receive-loop goroutine, no lock.

## Key Decisions [coverage: high -- 8 sources]
- **PowerToys 0.101 stream encryption is the default (0.6.3, 2026-09-15)** -- each direction sends a cleartext 32-byte header (16B PBKDF2 salt + 16B IV, random per connection, 100k iterations). `legacy_crypto = true` (via `SetLegacyCrypto`) restores the fixed salt/IV at 50k iterations for PowerToys 0.100.2 and older.
- **Send half opens before receive half** -- PowerToys builds its streams lazily and may read before writing; blocking on its header first would deadlock both ends. Harmless in legacy mode (no header).
- **IPv6-safe address formatting (0.6.3)** -- peer addresses for control and file connections are built with `net.JoinHostPort` in `cmd/mwb/main.go` so IPv6 literals get brackets.
- **File channel on the clipboard port (0.6.1, 2026-08-01)** -- MWB has `skClipboardServer` on the base port and `skMessageServer` on base+1; only the former routes into `ShakeHand` and the file receiver. `DialFile` targets the base port and `ListenFileChannel` serves it. The control listener keeps the same first-packet branch so two Linux clients interoperate on one port.
- **Both halves of the file-channel handshake are exchanged (0.6.1)** -- raw, **unstamped** 64-byte `DATA` headers via `sendChannelHeader`/`recvChannelHeader`. Outbound sends require a valid `Clipboard`/`ClipboardPush` reply, so a rejected channel is no longer logged as success. The accept side answers with `ClipboardPush` carrying the **active control connection's machine ID** (`activeMachineID`), because PowerToys checks `ResolveID(name) == Src` and `IsConnectedTo(Src)`.
- **First packet declares file direction** -- `ClipboardPush` = dialer sends; `Clipboard` = dialer requests the peer's file. `DialFile` announces `ClipboardPush` with `PostActionOther` so the file lands on the Windows clipboard for Explorer paste.
- **Pull by dialing out (2026-09-28, `0213a5d`)** -- `FilePuller` dials with kind `Clipboard` and `Des = IDAll` (as MWB's `GetRemoteClipboard`), still `PostActionOther` and the control connection's `MachineID`. Works whenever Linux can reach Windows, unlike waiting for a `ClipboardAsk` connect-back. A single `filePullTimeout = 5m` deadline bounds the whole pull (no per-write hook to refresh, unlike `idleWriter` on sends).
- **Outbound copies validated before dialing (0.6.1)** -- `filetransfer.Sendable` runs first; multi-file selections are logged and skipped (MWB moves one file per copy).
- **60s idle write deadline on file sends (0.6.1)** -- `idleWriter` refreshes the deadline per write; total time is uncapped so slow 100 MB transfers work, but a wedged peer cannot block the reconnect loop (which waits on the clipboard manager's WaitGroup).
- **Peer allowlist widened to the local network (0.6.0, 2026-07-31)** -- `isAllowedPeer` accepts the resolved configured IPs, plus any private (RFC1918/ULA) or link-local unicast source; globally routable and loopback are refused; empty allowlist fails closed. Fixes a dual-stack Windows host connecting from an IPv6 link-local address (5 reconnects in 20 min). Widens who may *attempt* the handshake, never who passes it -- the shared key remains authentication. Hostnames are resolved once at listener start (3s timeout) so untrusted connects cannot trigger DNS.
- **Bounded pending handshakes** -- `maxPendingHandshakes = 4` semaphore on both listeners; excess connections are closed.
- **Retry outbound until available** -- `ConnectWithRetry` replaces one-shot dial; result channel is unbuffered so a losing outbound conn is closed.
- **Two-sided half-open detection** -- receive silence (`lastRecv` > 15s) plus send-queue stall (`TIOCOUTQ` non-draining > 15s, Linux only) both close the conn to force reconnect. Catches the asymmetric case where the peer keeps sending but stops reading after lock/suspend.
- **Far-edge activation filtering (0.5.1, 2026-07-02)** -- `ShouldActivate` / `ShouldReclaim` let the entrypoint reject `MachineSwitched`/`NextMachine` that do not match the configured `-edge`. Both activation packets fire `OnBecameActive` (needed for the deferred clipboard pull) plus their specific callback.
- **AltGr chord handling (0.5.1)** -- Ctrl-down is held pending; if right-Alt follows, the synthetic Ctrl is dropped (and its later up suppressed) so German `@ ~ |` work. Pending Ctrl flushes before any non-keyboard packet or non-AltGr key.
- **Dual-mode connection** -- listen inbound AND dial outbound at once; first to connect wins, the loser is reaped. Instant reconnect after Windows lock/unlock. See [wayland-x11-dual-path](../concepts/wayland-x11-dual-path.md) for the separate display-path split.
- **Proactive 5s HeartbeatEx** -- Windows drops clients silent for ~10s; a failed send closes the conn.
- **`InboundMultiplier` as constant gain** -- inbound is absolute; 1.0 mirrors exactly (values <= 0 treated as 1.0); other values scale deltas, with jumps over 4096 snapped so switch-in never flies.
- **Release held keys on transition** -- `MachineSwitched`, `HideMouse` and disconnect call `releaseAllKeys`, which also clears half-built AltGr state. See [release-held-state-on-transition](../concepts/release-held-state-on-transition.md).

## Gotchas [coverage: high -- 8 sources]
- `SendPacket`, `SendPackets` and `sendChannelHeader` must hold `sendMu` for the whole `enc.Write` -- `cipher.CBCEncrypter` mutates IV state per call. See [serialized-crypto-writes](../concepts/serialized-crypto-writes.md).
- Clipboard text/image sequences must go through `SendPackets` so no heartbeat or input packet interleaves; the Windows deflate decoder would splice the streams.
- **Never `SendPacket` a file-channel header** -- stamping bytes 1-3 corrupts the 32-bit package type and PowerToys silently rejects the channel. `recvChannelHeader` errors if those bytes are non-zero as a regression guard; `RecvPacket` would reject an unstamped header as a magic mismatch.
- **Dial the clipboard port for files, not the control port** -- the control port answers with a `Handshake` and never reads the transfer; the dial succeeds so failures are silent.
- On the accept side, **read the first packet before sending anything** -- a file-sending peer aborts on an unexpected first packet. Then reply with a header naming us, or a pushing Windows client waits out its 30s receive timeout and reports rejection.
- File-channel ack must reuse the active control `MachineID` (`serveFileChannel` sets `conn.MachineID = controlID`); with no active control connection (ID 0) the channel is rejected.
- Do not call `Conn.Close()` on a file channel -- it writes a stamped `ByeBye`; close `conn.raw` instead (`FileSender.Send`, `DialFile` callers).
- **HandshakeAck Src must be our MachineID** or the server stores ID.NONE and never routes back; **HeartbeatEx with Des=255** after handshake triggers the server's machine-pool registration.
- On heartbeat failure or liveness expiry `startHeartbeat` must `Close()` and return, otherwise `RecvPacket` blocks forever and reconnect never fires.
- Send-stall detection is a no-op on non-Linux builds (`sendq_other.go`); a non-`syscall.Conn` or failed ioctl also returns `ok=false` and is skipped.
- `SetLegacyCrypto` is process-global and not meant to change at runtime; a wrong setting shows as stream setup / IV-block read failure, not an auth error. Upgrading PowerToys needs the flag flipped.
- Resolution failure at startup disables inbound (control or file) but leaves outbound retry working; a DNS-name host is never re-resolved while running.
- Loopback is intentionally not an allowed peer (`isLocalNetwork` is private or link-local only), so local tests use the literal `127.0.0.1` as the configured host to hit the exact-match path.
- `ListenAndAccept` closes its result channel only after all in-flight handshake goroutines finish; a nil `InboundFile` closes file connections (the pre-file-transfer behaviour).
- `ReceiveLoop` drops Matrix packets other than `Hi` and treats `Handshake` after setup as ignorable; file/drag-drop packet types 70/71/72/75 are only debug-traced in `Handler` (`tracePacket`) -- the bytes travel on the separate channel.

## Sources
- [internal/network/client.go](../../internal/network/client.go)
- [internal/network/receiver.go](../../internal/network/receiver.go)
- [internal/network/filelisten.go](../../internal/network/filelisten.go)
- [internal/network/filesend.go](../../internal/network/filesend.go)
- [internal/network/sendq_linux.go](../../internal/network/sendq_linux.go)
- [internal/network/sendq_other.go](../../internal/network/sendq_other.go)
- [internal/network/handler.go](../../internal/network/handler.go)
- [internal/network/client_test.go](../../internal/network/client_test.go)
- [internal/network/peer_allowlist_test.go](../../internal/network/peer_allowlist_test.go)
- [internal/network/filechannel_test.go](../../internal/network/filechannel_test.go)
- [internal/network/filesend_test.go](../../internal/network/filesend_test.go)
- [internal/network/handler_test.go](../../internal/network/handler_test.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [docs/architecture.md](../../docs/architecture.md)
- [docs/file-transfer.md](../../docs/file-transfer.md)
- [CHANGELOG.md](../../CHANGELOG.md)
