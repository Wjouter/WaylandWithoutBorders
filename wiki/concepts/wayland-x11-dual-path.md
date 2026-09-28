---
concept: Wayland / X11 Dual Path
last_compiled: 2026-09-28
topics_connected: [capture, clipboard, entrypoint, infrastructure]
status: active
---

# Wayland / X11 Dual Path

## Pattern
The project supports both X11 and Wayland, and the two display servers expose fundamentally different capabilities. Rather than a runtime abstraction layer, the codebase selects between paths in three coordinated ways: **build tags** (compile-time, for the cgo/libei dependency), **session detection** (runtime, choosing a driver), and **subprocess selection** (which CLI tool to shell out to). The rule that keeps this coherent: the default build must stay cgo-free and X11-capable; Wayland is additive and opt-in.

## Instances
- **build tag** in [capture](../topics/capture.md): `portal_wayland.go` + `ei_cgo.go` are `//go:build linux && wayland`; `wayland_stub.go` is `//go:build linux && !wayland` and returns "rebuild with -tags wayland". libei (cgo) is only pulled in for the Wayland build.
- **build target** in [infrastructure](../topics/infrastructure.md): `make build` (X11, no cgo) vs `make build-wayland` (`CGO_ENABLED=1 -tags wayland`).
- **runtime session detection** in [entrypoint](../topics/entrypoint.md): `isWayland()` chooses `RunWayland` vs the X11 `Capturer`, deliberately *failing toward Wayland* (globs `wayland-[0-9]*`) because wrongly taking the X11 path can lock the session.
- **subprocess selection** in [clipboard](../topics/clipboard.md): `onWayland()` picks `wl-copy`/`wl-paste` vs `xclip` for local clipboard access.

## What This Means
Adding a display-server-specific capability means touching all three layers consistently: gate the new code behind the `wayland` tag if it needs libei/portal, add a stub for the non-Wayland build so the package still compiles, and route runtime selection through the existing `isWayland()`/`onWayland()` checks rather than re-reading env vars ad hoc. The asymmetry is intentional — X11 is the always-available baseline, Wayland is the richer opt-in — so never let a Wayland-only dependency leak into the default build.

## Sources
- [capture](../topics/capture.md)
- [clipboard](../topics/clipboard.md)
- [entrypoint](../topics/entrypoint.md)
- [infrastructure](../topics/infrastructure.md)
