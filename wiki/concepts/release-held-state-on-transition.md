---
concept: Release Held State on Transition
last_compiled: 2026-09-28
topics_connected: [input, network, capture, entrypoint]
status: active
---

# Release Held State on Transition

## Pattern
Bidirectional input means a key-down can happen on one machine while the matching key-up happens on the other — or never arrives at all because the link dropped mid-press. The same is true of mouse buttons, isolated input devices, and blocked goroutines. Every "handoff" moment (cursor leaves, machine switch, disconnect) is a point where locally-held state can be orphaned and stay stuck until the process restarts. The recurring fix: track what is held, and lift **all of it** at every transition, defensively.

## Instances
- **2026-07** in [input](../topics/input.md) + [network](../topics/network.md): a held modifier (Shift/Ctrl/Alt) stayed pressed after switching screens or a drop. `VirtualKeyboard` gained a `pressed` map + `ReleaseAll()`; the handler calls it on `HideMouse` (cursor leaving), `MachineSwitched` (defensive, clears stale state before a new session), and on receive-loop exit.
- **on disconnect** in [entrypoint](../topics/entrypoint.md): `main.go` calls `handler.ReleaseHeldKeys()` right after `ReceiveLoop` returns, so a dropped link doesn't strand a modifier.
- **v0.4.0** in [capture](../topics/capture.md): `monitorDevice` goroutines blocked on `f.Read()` accumulated across reconnects — `Stop()` now closes device fds and `wg.Wait()`s them. Same class of bug: state (goroutines) held past a transition.
- **2026-07-30** in [capture](../topics/capture.md): `xinput disable` state was global and could strand the machine with no input after a crash; `EVIOCGRAB` replaced it because the grab is owned by the fd, so the kernel restores input on close/crash/SIGKILL. `applyIsolation` derives direction from `c.active` so a late release can't undo a newer grab.
- **0.6.3 (2026-09-15)** in [capture](../topics/capture.md): `recenter()` warps the cursor *before* grabs are dropped on every local return, and a grabbed absolute pointer emitting `EV_ABS` triggers `SetActive(true)` as a recovery path.

## What This Means
"Release everything" belongs at the transition boundary, not spread across each key/button/device path — one `ReleaseAll()` in the shared device beats a guard in every caller. Mirror what PowerToys itself does (its `ReleaseAllKeys` on `HideMouse`). When adding any new held resource (a grab, a lock, a goroutine, a pressed key), ask: what lifts it when the cursor leaves or the connection drops? If the answer is "a matching event that may never come," it needs a transition-time cleanup hook.

## Sources
- [input](../topics/input.md)
- [network](../topics/network.md)
- [capture](../topics/capture.md)
- [entrypoint](../topics/entrypoint.md)
