---
topic: capture
type: codebase
last_compiled: 2026-09-28
source_count: 13
status: active
---

# capture

## Purpose [coverage: high -- 9 sources]
`internal/capture` is the outbound (Linux -> Windows) half of bidirectional mode: it detects when the local cursor hits a screen edge, isolates local keyboards/pointers so both cursors don't move, reads local mouse/keyboard events, and forwards them as MWB packets while dead-reckoning a virtual "remote cursor" (normalized `0..65535`, `normMax`) to know when to hand control back. Two drivers share one forwarding core: an **X11 driver** (persistent X11 connection for edge polling + raw `/dev/input/event*` reads + `EVIOCGRAB` isolation) and a **Wayland driver** (InputCapture portal + libei, build tag `wayland`).

## Architecture [coverage: high -- 9 sources]
The `Capturer` forwarding logic (`handleEvent` -> `handleRel`/`handleKey`, `addMotionLocked`, `afterMotionLocked`, `sendMouseLocked`) is shared; only the event source and switch triggers differ per driver.

Key files:
- [capture_linux.go](../../internal/capture/capture_linux.go) -- `Capturer`, the X11 driver (`Run`, `pollCursorEdge`, `addDevice`, `refreshDevices`, `monitorDevice`, `applyIsolation`/`setIsolation`), the shared forwarding methods, and `DetectDisplay` (DISPLAY -> `loginctl` -> `/tmp/.X11-unix` scan -> `:0`, plus XAUTHORITY autodetect).
- [grab_linux.go](../../internal/capture/grab_linux.go) -- input isolation primitives: `setGrab` (`EVIOCGRAB` ioctl), `isGrabTarget` (capability-bitmask classifier via `EVIOCGBIT`), `isVirtualDevice` (sysfs `/devices/virtual/` check), `hasRelativePointerAxes`, `testBit`.
- [pointer_x11_linux.go](../../internal/capture/pointer_x11_linux.go) -- `pointerPositioner` interface (`Position`, `MoveTo`, `Close`) and `x11Pointer`: one `jezek/xgb` connection for the capturer's lifetime; `QueryPointer` for position, `WarpPointerChecked` for recentering.
- [portal_wayland.go](../../internal/capture/portal_wayland.go) (`linux && wayland`) -- `RunWayland` + `portal`: godbus client for `org.freedesktop.portal.InputCapture` (`CreateSession2`, `Start`, `GetZones`, `SetPointerBarriers`, `ConnectToEIS`, `Enable`, `Activated`/`Deactivated`/`Disabled` signals, `Release`). A 2ms `eiLoop` feeds libei events into the shared `Capturer` (`FeedMotion`, `FeedWheel`, `FeedEvent`).
- [ei_cgo.go](../../internal/capture/ei_cgo.go) (`linux && wayland`, cgo, `libei-1.0`) -- thin libei receiver wrapper; [wayland_stub.go](../../internal/capture/wayland_stub.go) (`linux && !wayland`) -- `RunWayland` stub returning a "rebuild with -tags wayland" error.
- [screen_linux.go](../../internal/capture/screen_linux.go) -- `GetScreenSizeXrandr` (parses the `*` line of `xrandr --current`, falls back to 1920x1080).

X11 switch flow: `pollCursorEdge` ticks every 10ms, calls `pointer.Position()`, arms `canSwitch` once the pointer is more than `rearmDistance` (20px) from the edge, and fires at `x <= 1` (left) or `x >= Width-1` (right). It then sets `active=false`, seeds `remoteX/remoteY`, calls `applyIsolation()` (grab), `NotifyRemoteSwitch()`, and sends a 5-packet `WM_MOUSEMOVE` burst (5ms apart) to the entry point. Return: `afterMotionLocked` sees the virtual cursor cross back over the entry edge (after `canReturn` armed), then `recenter()` (warp via `pointer.MoveTo(SafeEntryPosition())`) **before** `applyIsolation()` (release).

## Talks To [coverage: high -- 5 sources]
- **[network](network.md)** (in-process) -- forwards via `Conn.SendPacket`; `network.Handler` calls back into the capturer through `ShouldReclaim` -> `AcceptsReclaim`, `ShouldActivate` -> `AcceptsActivation`, and `OnActivated`/`OnReclaimed` -> `SetActive(true)` (X11). Sends are serialized, see [serialized-crypto-writes](../concepts/serialized-crypto-writes.md).
- **[input](input.md)** (in-process) -- `input.KeyCodeToVK` and `input.BTN_LEFT..BTN_EXTRA` to build Windows keyboard/mouse packets.
- **[entrypoint](entrypoint.md)** (in-process) -- [cmd/mwb/main.go](../../cmd/mwb/main.go) picks `RunWayland` vs `New(...).Run()` by session type; sets `cap.OnActivated = clipMgr.HandleActivation` (clipboard) on both paths. On Wayland the handler's `OnActivated`/`OnReclaimed` are overwritten with `portal.ReleaseRemote`.
- **[clipboard](clipboard.md)** -- `Capturer.OnActivated` fires on every remote -> local transition so the clipboard manager can react.
- **Kernel / X server / compositor** -- `/dev/input/event*` + `EVIOCGRAB`/`EVIOCGBIT` (X11 driver), X11 core protocol via xgb, `xrandr` (screen size), `loginctl` (display detection), or the InputCapture portal + libei (Wayland).

## API Surface [coverage: high -- 6 sources]
- Construction/lifecycle: `New(conn, ScreenInfo, edgeSide) *Capturer`, `Run() error`, `Stop()`, `SetActive(bool)`, `IsActive()`, `SetAccelMultiplier(float64)` (non-positive ignored), `OnActivated func()` field.
- Handoff gates used by `main.go`: `AcceptsReclaim(requestX int32)` (local edge must match; `reclaimEdgeMargin = 8192`), `AcceptsActivation()` (remote `MachineSwitched` only honored when the dead-reckoned cursor is within `returnEdgeMargin = normMax/40` of the return edge), `SafeEntryPosition()`.
- Shared feed API (Wayland, also usable by tests): `FeedEvent(typ, code, value)`, `FeedMotion(dx, dy float64)`, `FeedWheel(vertical, horizontal)`, `EnterRemoteEdge(edge, perpFrac)`, `EdgeReentry(edge, perpFrac)`, `NotifyRemoteSwitch()`.
- Wayland: `RunWayland(conn, handler, edgeSide, edges, switchModifier, accel) (*Capturer, func(), error)`.
- Helpers: `DetectDisplay()`, `GetScreenSizeXrandr()`, `ScreenInfo{Width, Height}`.

## Data [coverage: high -- 5 sources]
`Capturer` state (under `c.mu` unless noted): `active`, `edgeSide`/`activeEdge` (left/right/top/bottom; `activeEdge` is the edge crossed on entry), `remoteX/remoteY` (normalized virtual cursor), `accX/accY` (sub-pixel carry), `accelMult` (default `defaultAccelMultiplier = 2.0`), gates `canSwitch`/`canReturn`, `lastSwitch` (100ms debounce), `switchSent` (100ms grace after a switch during which events are dropped), `lastActivated`, `hotkeyCtrl/hotkeyAlt`, `stopped`, and `devices map[string]*trackedDevice` keyed by `/dev/input/eventN` path. `trackedDevice{file, grab, grabbed}`: `grab` = is a keyboard/pointer target, `grabbed` = exclusive grab currently held. `grabMu` serializes isolation changes and is never held with `mu`. Test seams: `setGrabFn`, `findDevicesFn`, `pointer` (interface). The Wayland `portal` keeps `restore_token` at `os.UserConfigDir()/mwb/inputcapture.token` (mode 0600) so the permission prompt appears once.

Constants worth knowing: `switchMargin = normMax/10` (virtual entry offset from the return edge), `entryClearance = 50` px and `rearmDistance = 20` px (local side), `touchpadPxPerNotch = 30` (Wayland scroll), wheel mapped at `value*120` (WHEEL_DELTA).

## Key Decisions [coverage: high -- 9 sources]
Newest first.
- **Cursor entry offsets shrunk (0.6.3, 2026-09-15)** -- local return lands 50px inside the shared edge (`entryClearance`, bounded by `entryInset` for narrow screens); Windows entry point and the tracked virtual cursor use the same position; the crossing height is preserved (`remoteY` mapped back onto the local height in `SafeEntryPosition`); inward-motion gates (`canSwitch`, `canReturn`) kept. CHANGELOG and [docs/architecture.md](../../docs/architecture.md) state the remote offset as 8%, but the code constant `switchMargin = normMax/10` is 10% of the normalized range -- trust the code.
- **Recenter before release (0.6.3)** -- `recenter()` warps the cursor (`SafeEntryPosition`) before `applyIsolation()` drops the grabs on every local return path (`SetActive`, `afterMotionLocked`). Otherwise in-flight physical motion drives the cursor back into the edge and re-triggers the switch (`TestReturnKeepsHeightAndRecentersBeforeRelease`).
- **Split-interface mouse recognition (0.6.3)** -- `isGrabTarget` treats any device with both `REL_X` and `REL_Y` as a pointer (`hasRelativePointerAxes`), not requiring `BTN_MOUSE`, because some USB receivers put motion and buttons on different evdev nodes.
- **Absolute-pointer recovery path (0.6.3)** -- a grabbed touchpad/tablet emitting `EV_ABS` triggers `SetActive(true)` with a warning; `monitorDevice` only passes ABS events through when the device is `grab && grabbed`. This is recovery, not touchpad forwarding. See [README.md](../../README.md) limitation note.
- **Persistent X11 connection (0.6.2)** -- `x11Pointer` (xgb `QueryPointer`/`WarpPointerChecked`) replaced spawning `xdotool getmouselocation` every 10ms; `xdotool` is no longer used in capture code (only comments remain).
- **`EVIOCGRAB` replaces `xinput disable` (commits 0717189, 771c4a6)** -- the grab is owned by the file descriptor, so the kernel restores input on close, crash, SIGKILL or OOM. `xinput` state was global and could strand the machine with no input. `Stop()` deliberately has no separate release step. Isolation direction is derived from `c.active` inside `grabMu` (`applyIsolation`) so a late release from a finished switch-back can't undo a newer grab (dual-cursor bug of 2026-07-30). See [release-held-state-on-transition](../concepts/release-held-state-on-transition.md).
- **Far-edge return rejection (commit 438fa58)** -- `AcceptsReclaim`/`AcceptsActivation` refuse NextMachine/MachineSwitched that don't come through the shared edge (Windows matrix wrap/rotation).
- **One portal API replaces three X11 tools** -- pointer barriers replace edge polling, portal suppression replaces grabbing, `Release(session, cursor_position)` replaces cursor warping; `returnLocal != nil` makes `applyIsolation` a no-op (a second grab would leave input dead). Wayland is opt-in at build time (`-tags wayland`, cgo + libei); see [wayland-x11-dual-path](../concepts/wayland-x11-dual-path.md).
- **Any-edge + modifier-gated switching on Wayland** (`edges`, `switch_modifier`; `gatedEnter` waits 80ms for libei modifier state, else `EdgeReentry` + `Release`); X11 is left/right only. Remembered permission via `persist_mode=2` + `restore_token`.

## Gotchas [coverage: high -- 8 sources]
- **Never hold `c.mu` when calling `applyIsolation()`** (it takes `grabMu` then `c.mu` via `IsActive`/`setIsolation`); Go mutexes aren't reentrant. `SetActive` and `afterMotionLocked` unlock first (`afterMotionLocked` re-locks before returning). `TestSetActive_NoDeadlockOnActivate`.
- **Open devices `O_NONBLOCK`** -- otherwise the fd bypasses Go's poller, `Close()` can't interrupt a parked read, and `Stop()` hangs in `wg.Wait()` on silent nodes (power buttons, jack detect). `TestStop_DrainsEvenWhenDevicesAreSilent`. `wg.Add` in `addDevice` must happen under the lock that guards `c.stopped`.
- **Never grab virtual (uinput) devices** -- `isVirtualDevice` fails closed (error => treated as virtual), otherwise mwb's own injected input or input-remapper/ydotool output would be swallowed. Power/sleep buttons, lid switches, media/brightness keys are never grabbed (last-resort recovery, and they aren't forwarded).
- **Refresh the device set before grabbing** -- `applyIsolation` calls `refreshDevices()` when suppressing so hot-plugged mice/receivers don't leak motion while the cursor is remote. Re-grabbing an already grabbed fd returns EBUSY, so `setIsolation` only touches devices not in the target state; releasing an ungrabbed device (EINVAL) counts as success.
- **Grab is fd-scoped** -- a new `Capturer` needs no cleanup for the old one; Wayland portal path must never `EVIOCGRAB`.
- **Absolute pointers**: touchpad/tablet motion is not forwarded; use a relative mouse for Linux -> Windows control.
- **Two return insets**: X11 `recenter` uses `SafeEntryPosition` (50px); the Wayland `returnLocal` path uses `localReentryLocked` (100px inset), and `portal.ReleaseRemote` (server-driven returns) uses `SafeEntryPosition`.
- **Both `OnActivated` and `OnReclaimed` must move the cursor off the edge**, or the edge re-triggers and the cursor looks frozen; `SetActive` always resets `canSwitch=false`/`canReturn=false`.
- **Hotkey**: Ctrl+Alt+Right (evdev codes 29/97, 56/100, 106) forces a return to local while remote.
- Auto-repeat key events (value 2) are forwarded as key-downs (Windows injected keys don't repeat); mouse-button auto-repeat is dropped. Keyboard events are read from the device fd even while grabbed -- the grabbing fd is the only one that sees them.
- Tracking is open-loop dead-reckoning (`accel_multiplier` scaling), so the virtual cursor can drift from the real Windows cursor over long sessions.

## Sources
- [internal/capture/capture_linux.go](../../internal/capture/capture_linux.go)
- [internal/capture/grab_linux.go](../../internal/capture/grab_linux.go)
- [internal/capture/pointer_x11_linux.go](../../internal/capture/pointer_x11_linux.go)
- [internal/capture/portal_wayland.go](../../internal/capture/portal_wayland.go)
- [internal/capture/ei_cgo.go](../../internal/capture/ei_cgo.go)
- [internal/capture/wayland_stub.go](../../internal/capture/wayland_stub.go)
- [internal/capture/screen_linux.go](../../internal/capture/screen_linux.go)
- [internal/capture/capture_linux_test.go](../../internal/capture/capture_linux_test.go)
- [internal/capture/grab_linux_test.go](../../internal/capture/grab_linux_test.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [docs/architecture.md](../../docs/architecture.md)
- [README.md](../../README.md)
- [CHANGELOG.md](../../CHANGELOG.md)
