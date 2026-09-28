---
topic: protocol
type: codebase
last_compiled: 2026-09-28
source_count: 12
status: active
---

# protocol

## Purpose [coverage: high -- 8 sources]
`internal/protocol` is the wire-format core: it defines every MWB packet type, marshals/unmarshals the 32- and 64-byte packet layout, derives AES-256 keys from the PowerToys security key, stamps/validates the 24-bit magic and checksum, and wraps TCP streams in AES-256-CBC. Everything that touches the network ([network](network.md), [clipboard](clipboard.md), [filetransfer](filetransfer.md)) depends on it. It reimplements PowerToys Mouse Without Borders' on-the-wire behaviour, including reverse-engineered quirks (zero-packet-ID drops, checksum layout, the two-generation stream encryption, the payload-union overlap on clipboard packets).

## Architecture [coverage: high -- 8 sources]
Four source files, each one concern (each with a `_test.go` sibling):

- [types.go](../../internal/protocol/types.go) -- `PackageType` enum (`Hi`=2, `Hello`=3, `ByeBye`=4, `Heartbeat`=20, `Awake`=21, `HideMouse`=50, `HeartbeatEx`=51..`HeartbeatExL3`=53, `Clipboard`=69, `ClipboardDragDrop`=70, `ClipboardDragDropEnd`=71, `ExplorerDragDrop`=72, `ClipboardCapture`=73, `CaptureScreenCommand`=74, `ClipboardDragDropOp`=75, `ClipboardDataEnd`=76, `MachineSwitched`=77, `ClipboardAsk`=78, `ClipboardPush`=79, `NextMachine`=121, `Keyboard`=122, `Mouse`=123, `ClipboardText`=124, `ClipboardImage`=125, `Handshake`=126, `HandshakeAck`=127, `Matrix`=128, `Error`=0xFE, `Invalid`=0xFF); `WM_*` mouse and `LLKHF_*` keyboard flag constants; `PacketSize=32` / `PacketSizeEx=64`; `IDAll=255`; `MoveMouseRelative=100000`; `IsBigPacket()`; and the newer `ClipboardPostAction` (`PostActionOther=0`, `PostActionDesktop=1`).
- [packet.go](../../internal/protocol/packet.go) -- `Packet` (with `MouseData`, `KeyboardData`, `HandshakeData`, `ClipboardData []byte`, `PostAction`, unexported `machineName [32]byte`, and `Raw` diagnostics bytes), `Marshal`, `UnmarshalPacket`, `SetMachineName`/`MachineName`.
- [crypto.go](../../internal/protocol/crypto.go) -- two key-derivation generations plus stamping: legacy `DeriveKey` (PBKDF2-SHA512, 50,000 iters, fixed salt) and `FixedIV`; current `DeriveKeyWithSalt` (100,000 iters, per-connection salt) with `SaltSize=16` / `HeaderSize=32`; `Get24BitHash`, `StampPacket`, `ValidatePacket`, `ClearStamp`.
- [stream.go](../../internal/protocol/stream.go) -- `EncryptWriter`/`DecryptReader` (AES-256-CBC block streams) and the header-aware constructors `NewEncryptWriterWithHeader` / `NewDecryptReaderWithHeader` used for PowerToys >= 0.101.

## Talks To [coverage: high -- 6 sources]
- **[network](network.md)** (in-process) -- builds/parses packets; `newEncryptWriter`/`newDecryptReader` in [client.go](../../internal/network/client.go) choose between the header-based and legacy constructors according to `network.SetLegacyCrypto` (driven by [config](config.md) `legacy_crypto`). Also caches `Get24BitHash` and the legacy key.
- **[clipboard](clipboard.md)** (in-process) -- builds file-channel opening packets with `PostAction: protocol.PostActionOther` ([clipboard_linux.go](../../internal/clipboard/clipboard_linux.go)).
- **[filetransfer](filetransfer.md)** (in-process, via network/clipboard) -- the separate file connection on the base port reuses the same encrypted-stream wrappers; see [file-transfer.md](../../docs/file-transfer.md).
- **PowerToys MWB on Windows** (TCP :15100 files / :15101 control) -- the format is dictated by PowerToys; constants mirror its C# source.
- **[selfupdate](selfupdate.md)** -- no dependency; listed only because release notes for `mwb update` and the 0.101 crypto change ship together (see [CHANGELOG](../../CHANGELOG.md)).

## API Surface [coverage: high -- 6 sources]
- Legacy crypto: `DeriveKey(securityKey string) []byte`, `FixedIV() []byte` (ASCII `"1844674407370955"`).
- Current crypto: `DeriveKeyWithSalt(securityKey string, salt []byte) []byte`; constants `SaltSize`, `HeaderSize`.
- Stream: `NewEncryptWriter(w, key, iv)`, `NewDecryptReader(r, key, iv)`, `NewEncryptWriterWithHeader(w, securityKey)` (generates random 32-byte header, writes it in the clear, returns keyed writer), `NewDecryptReaderWithHeader(r, securityKey)` (blocks until the peer's 32-byte header arrives).
- Stamping: `Get24BitHash(key) uint32`, `StampPacket(buf, magic)`, `ValidatePacket(buf, magic) error`, `ClearStamp(buf)`.
- Packets: `(*Packet).Marshal() []byte`, `UnmarshalPacket(buf) (*Packet, error)`, `SetMachineName`, `MachineName`, `IsBigPacket(pt)`.

## Data [coverage: high -- 5 sources]
Owns no persistent state. Wire layout:
- Bytes 0-15: type, checksum (byte 1), magic (bytes 2-3), packet ID (little-endian int32, must be non-zero), `Src`/`Des` machine IDs.
- Bytes 16-31: payload union -- `Mouse` (X/Y/WheelDelta/DwFlags; also `NextMachine`/`HideMouse`), `Keyboard` (DateTime int64 / WVk / DwFlags), `Handshake` (Machine1-4), or -- for clipboard types -- raw clipboard data.
- Bytes 32-63 (big packets only): 32-byte space-padded ASCII machine name; on clipboard packets these bytes are also payload (48 bytes total from offset 16).
- `ClipboardPostAction` occupies offset 16 on the packet that opens a file channel (no `ClipboardData`).
- Encrypted stream (>= 0.101): 32 cleartext bytes (16 salt + 16 IV) per direction, then CBC ciphertext. Legacy: ciphertext only, key/IV fixed.

## Key Decisions [coverage: high -- 7 sources]
- **2026-09-15 (0.6.3), commit 9a3a3a3 -- support PowerToys 0.101 stream encryption.** PowerToys PRs #48742/#49600 replaced the fixed PBKDF2 salt/IV with a random per-connection salt and IV sent as a cleartext header, and raised iterations from 50,000 to 100,000. The magic number (`Get24BitHash`) was left unchanged. Legacy behaviour is kept behind `legacy_crypto` for peers on PowerToys <= 0.100.2 (see [config](config.md)).
- **Each direction writes its own header before reading the peer's** -- `NewEncryptWriterWithHeader` must be created (and flushed) before blocking in `NewDecryptReaderWithHeader`, because PowerToys creates streams lazily and may read before writing.
- **2026-08-01 (0.6.1) -- machine name decoded on clipboard packets and `PostAction` overlay.** `UnmarshalPacket` used to skip bytes 32-63 whenever `ClipboardData` was set (always, for clipboard types), so the file-channel opener's name was unreadable and PowerToys' `ResolveID(name) == Src` check failed. Both readings are now decoded; the caller knows which applies. `ClipboardPostAction` documents that neither value selects Downloads (`Other` = clipboard staging, `Desktop` = Desktop\MouseWithoutBorders).
- **Legacy fixed salt & IV from `uint64.MaxValue`** -- salt is UTF-16LE of `"18446744073709551615"`; the IV is its first 16 ASCII chars. Hard-coded because PowerToys hard-coded them; the security key is the only secret.
- **Packet ID must be non-zero** -- the server's dedup ring buffer is zero-initialized, so ID=0 packets are silently dropped (enforced by callers in [network](network.md)).
- **Magic + checksum over bytes 2-31** -- `StampPacket`/`ValidatePacket` implement PowerToys' 24-bit magic (top 16 bits compared) and additive byte checksum; a mismatch means a wrong security key.

## Gotchas [coverage: high -- 6 sources]
- File-channel handshake headers are raw `DATA` structs, not control packets: stamping them changes the type field and PowerToys rejects them (CHANGELOG 0.6.1). Only control packets go through `StampPacket`.
- `Get24BitHash` runs 50,000 SHA-512 rounds regardless of crypto generation; callers cache it. The current-scheme stream key cannot be cached, since the salt is per stream ([network](network.md) caches only the magic and the lazily derived legacy key).
- `NewDecryptReaderWithHeader` blocks until the peer sends 32 bytes; a mode mismatch (legacy vs current) shows up as a handshake/magic failure or garbage, not an explicit error.
- `EncryptWriter.Write` rejects lengths that are not a multiple of 16; `DecryptReader.Read` always reads full 16-byte-aligned blocks via `io.ReadFull`.
- `IsBigPacket` must match PowerToys' notion of which types are 64-byte, or marshalling desyncs the stream (any type with bit 128 set, i.e. `Matrix`, is also big).
- The CBC state is not goroutine-safe -- see concept [serialized-crypto-writes](../concepts/serialized-crypto-writes.md).
- `Packet.PostAction` is meaningful only on file-channel opening packets; on data-carrying clipboard packets the same four bytes are payload.

## Sources
- [internal/protocol/types.go](../../internal/protocol/types.go)
- [internal/protocol/packet.go](../../internal/protocol/packet.go)
- [internal/protocol/crypto.go](../../internal/protocol/crypto.go)
- [internal/protocol/stream.go](../../internal/protocol/stream.go)
- [internal/protocol/crypto_test.go](../../internal/protocol/crypto_test.go)
- [internal/protocol/stream_test.go](../../internal/protocol/stream_test.go)
- [internal/network/client.go](../../internal/network/client.go)
- [docs/architecture.md](../../docs/architecture.md)
- [docs/file-transfer.md](../../docs/file-transfer.md)
- [CHANGELOG.md](../../CHANGELOG.md)
- [README.md](../../README.md)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
