---
concept: Serialized Crypto Writes
last_compiled: 2026-09-28
topics_connected: [network, clipboard, capture, protocol, filetransfer]
status: active
---

# Serialized Crypto Writes

## Pattern
The MWB wire streams are AES-256-CBC, and `cipher.CBCEncrypter` mutates its internal IV state on every `Write`. It is therefore **not goroutine-safe**: two goroutines encrypting into the same stream interleave block state and corrupt everything downstream. But the daemon has many independent senders — the heartbeat loop, the clipboard manager, and the capture driver all push packets on the same connection concurrently. Every place that owns an encrypted stream must serialize writes with a mutex held across the *entire* logical send, not just per-packet.

## Instances
- **2026-06 (v0.4.0)** in [network](../topics/network.md): the `SendPacket` data race — concurrent calls from heartbeat, clipboard, and capture goroutines corrupted the AES stream. Fixed by adding `sendMu sync.Mutex` to `Conn`, held for the full `enc.Write`.
- **2026-07** in [network](../topics/network.md): `SendPackets` extends the same lock across a *multi-packet* sequence so a clipboard chunk burst can't be split by a heartbeat mid-sequence (atomic wire writes).
- **2026-08 (0.6.1)** in [network](../topics/network.md): `sendChannelHeader` also holds `sendMu`, and the file-channel handshake writes its raw 64-byte header through the same discipline (see [filetransfer](../topics/filetransfer.md)).
- **ongoing** in [clipboard](../topics/clipboard.md): the file-transfer channel opens its own `EncryptWriter` ([protocol](../topics/protocol.md) `stream.go`) on :15100 with the same discipline; `Manager` also serializes its own sends.
- **ongoing** in [capture](../topics/capture.md): the capture driver is one of the concurrent callers `sendMu` protects.

## What This Means
Any new goroutine that sends on an existing connection is a latent corruption bug unless it goes through the locked `SendPacket`/`SendPackets` path — never expose the raw `EncryptWriter`. The lock granularity is "one logical message," so multi-packet operations (clipboard chunks, switch bursts) need `SendPackets`, not a loop over `SendPacket`. This is a documented critical invariant in `docs/architecture.md`.

## Sources
- [network](../topics/network.md)
- [clipboard](../topics/clipboard.md)
- [capture](../topics/capture.md)
- [protocol](../topics/protocol.md)
- [filetransfer](../topics/filetransfer.md)
