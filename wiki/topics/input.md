---
topic: input
type: codebase
last_compiled: 2026-07-14
source_count: 9
status: active
---

# input

## Purpose [coverage: high -- 6 sources]
`internal/input` injects inbound Windows input into Linux (or macOS) and maps between Windows virtual-key codes and OS key codes in both directions. On Linux it drives a `/dev/uinput` virtual mouse + keyboard; on macOS it uses CoreGraphics. It also owns the keyboard-layout profiles that translate layout-sensitive Windows VK codes into physical evdev key positions.

## Architecture [coverage: high -- 6 sources]
Key files:
- [uinput.go](../../internal/input/uinput.go) -- `VirtualMouse` and `VirtualKeyboard` over `/dev/uinput`. Registers only the evdev keys present in the keymap (~120 ioctls, down from 767) and declares `INPUT_PROP_POINTER` so libinput doesn't misclassify the mouse. Keyboard tracks pressed keys and exposes `ReleaseAll()`.
- [keymap_linux.go](../../internal/input/keymap_linux.go) -- `VKToKeyCode` / `VKToKeyCodeForLayout`: Windows VK -> Linux evdev.
- [keyboard_layout_linux.go](../../internal/input/keyboard_layout_linux.go) -- layout profiles (`us`, `de`, `fr`, `be`, `es`, `it`, `gb`, `pt`, Nordic, Swiss `ch`, Dutch `nl`) + `ResolveKeyboardLayout`/`auto` detection.
- [reverse_keymap_linux.go](../../internal/input/reverse_keymap_linux.go) -- Linux evdev -> Windows VK (used by [capture](capture.md) when forwarding local keys).
- [buttons.go](../../internal/input/buttons.go) -- `BTN_LEFT/RIGHT/MIDDLE/SIDE/EXTRA` constants.
- [coregraphics.go](../../internal/input/coregraphics.go) -- macOS (`//go:build darwin`) mirror of the virtual devices, also with `ReleaseAll()`.
- [keymap_darwin.go](../../internal/input/keymap_darwin.go) -- VK -> macOS keycodes.

## Talks To [coverage: high -- 3 sources]
- **[network](network.md)** (in-process) -- `Handler` calls `VirtualMouse`/`VirtualKeyboard` via the `MouseDevice`/`KeyboardDevice` interfaces.
- **[capture](capture.md)** (in-process) -- uses `reverse_keymap` (`KeyCodeToVK`) and `BTN_*` to translate local evdev/EI events into Windows VK/mouse packets.
- **[entrypoint](entrypoint.md)** (in-process) -- `main.go` constructs the devices and calls `ResolveKeyboardLayout`.

## API Surface [coverage: high -- 4 sources]
- `CreateVirtualMouse(name)` / `CreateVirtualKeyboard(name)`.
- `VirtualMouse`: `MoveTo`, `ButtonDown/Up`, `Wheel`, `HWheel`, `Close`.
- `VirtualKeyboard`: `KeyDown`, `KeyUp`, `ReleaseAll`, `Close`.
- `VKToKeyCode(vk)` / `VKToKeyCodeForLayout(vk, layout)` / `KeyCodeToVK(code)`.
- `ResolveKeyboardLayout(cfg)`, `BTN_*` constants.

## Data [coverage: medium -- 2 sources]
`VirtualKeyboard` holds a `pressed map[uint16]bool` guarded by a mutex -- the held-key set that `ReleaseAll()` lifts. No persistent storage; devices are kernel `uinput` file descriptors closed on `Close()`.

## Key Decisions [coverage: high -- 4 sources]
- **Layout profiles, not scancodes** -- PowerToys keyboard packets carry Windows VK codes + flags but no hardware scan code or Unicode, and VK codes are layout-sensitive. Profiles map VK -> physical evdev position so the local XKB layout resolves the right character. `auto` detects the local layout; unknown profiles fall back to US-compatible.
- **Modifiers arrive as distinguished left/right VKs** (`0xA0`=LSHIFT, `0xA2`=LCTRL, `0xA4`=LALT), not the generic `0x10/0x11/0x12` -- the keymap and tests use the distinguished codes.
- **`INPUT_PROP_POINTER` + flat libinput accel** -- fixes Wayland cursor wobble by stopping libinput from applying its adaptive accel curve to bursty network-driven deltas (paired with `packaging/99-mwb-libinput.rules`).
- **Pressed-key tracking + `ReleaseAll()`** -- see concept [release-held-state-on-transition](../concepts/release-held-state-on-transition.md).

## Gotchas [coverage: high -- 3 sources]
- `VKToKeyCode(0x10)` (generic VK_SHIFT) returns false -- modifiers only map via the distinguished `0xA0`+ codes. Tests must use those.
- `/dev/uinput` needs the `input` group (or root); a permission error here is the most common first-run failure.
- Keyboard input may not work on the Windows lock screen (Winlogon desktop restriction) -- not a bug in this module.
- macOS path requires Accessibility permission or `CreateVirtualMouse` fails to read display dimensions.

## Sources
- [internal/input/uinput.go](../../internal/input/uinput.go)
- [internal/input/keymap_linux.go](../../internal/input/keymap_linux.go)
- [internal/input/keyboard_layout_linux.go](../../internal/input/keyboard_layout_linux.go)
- [internal/input/reverse_keymap_linux.go](../../internal/input/reverse_keymap_linux.go)
- [internal/input/buttons.go](../../internal/input/buttons.go)
- [internal/input/coregraphics.go](../../internal/input/coregraphics.go)
- [internal/input/keymap_darwin.go](../../internal/input/keymap_darwin.go)
- [docs/architecture.md](../../docs/architecture.md)
- [CHANGELOG.md](../../CHANGELOG.md)
