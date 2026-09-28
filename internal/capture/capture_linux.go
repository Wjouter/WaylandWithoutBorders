//go:build linux

// Package capture monitors the cursor position and evdev input events,
// forwarding them as MWB protocol packets when the cursor crosses a screen edge.
package capture

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/input"
	"github.com/lucky-verma/mwb-linux/internal/network"
	"github.com/lucky-verma/mwb-linux/internal/protocol"
)

const (
	evKey = 0x01
	evRel = 0x02

	relX      = 0x00
	relY      = 0x01
	relHWheel = 0x06
	relWheel  = 0x08

	inputEventSize = 24

	// The MWB wire protocol carries absolute cursor coordinates on a normalized
	// 0..normMax grid, so the receiver maps them to its own resolution. We track
	// the virtual remote cursor in that same normalized space — that's why no
	// remote screen resolution is needed (the Windows side auto-maps it).
	normMax = 65535

	// switchMargin is how far (in normalized units) inside the remote we enter
	// from, and how far you must move back before a return is armed. ~10% of the
	// range, matching the old 200px-of-1920 debounce.
	switchMargin = normMax / 10

	// Default speed multiplier on top of proportional (1:1 screen) mapping.
	// 2.0 ≈ traverse the remote in half a local-screen sweep, matching the old feel.
	defaultAccelMultiplier = 2.0

	// NextMachine landing requests use MWB's 0-65535 absolute coordinate space.
	// A legitimate reclaim must land on the local edge that is physically shared
	// with the remote. The margin is intentionally broad enough for MWB's tiny
	// 2px jump plus rounding, but narrow enough to reject the opposite far edge.
	reclaimEdgeMargin = 8192

	// returnEdgeMargin is how close (in normalized 0..normMax units) our
	// dead-reckoned remote cursor must be to its return edge before we accept a
	// remote MachineSwitched as a genuine hand-back. It is well inside the
	// switchMargin entry offset so the initial entry momentum can't be mistaken
	// for a return.
	returnEdgeMargin = normMax / 40

	// entryClearance keeps a return landing this many pixels inside the local
	// screen; rearmDistance is how far inward the cursor must move before the
	// local edge re-arms.
	entryClearance = 50
	rearmDistance  = 20
)

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// ScreenInfo holds screen dimensions.
type ScreenInfo struct {
	Width  int32
	Height int32
}

// Capturer monitors input and forwards events to the remote MWB host.
type Capturer struct {
	conn          *network.Conn
	screen        ScreenInfo
	active        bool   // true = cursor is on this machine
	edgeSide      string // "left" or "right"
	mu            sync.Mutex
	grabMu        sync.Mutex                 // serializes isolation changes; never held with mu
	setGrabFn     func(*os.File, bool) error // test seam; nil uses the real ioctl
	findDevicesFn func() ([]string, error)   // test seam; nil scans /dev/input
	pointer       pointerPositioner          // one persistent X11 connection for edge polling
	stopCh        chan struct{}
	wg            sync.WaitGroup            // tracks all goroutines for clean Stop()
	devices       map[string]*trackedDevice // open /dev/input/event* fds, keyed by path
	stopped       bool                      // set by Stop(); blocks new goroutines racing wg.Wait
	lastSwitch    time.Time                 // debounce outgoing switches
	switchSent    time.Time                 // when we last sent switch packets
	lastActivated time.Time                 // when cursor last arrived on this machine
	remoteX       int32                     // virtual cursor position on remote (normalized 0..normMax)
	remoteY       int32                     // virtual cursor position on remote (normalized 0..normMax)
	accX          float64                   // sub-pixel motion carry
	accY          float64                   // sub-pixel motion carry
	activeEdge    string                    // edge we crossed into the remote on: left/right/top/bottom
	accelMult     float64                   // speed multiplier on the normalized mapping (config: accel_multiplier)
	edgeY         int32                     // Y position where cursor left local screen
	canSwitch     bool                      // true once cursor has been away from edge since activation
	canReturn     bool                      // true once cursor has moved away from the remote return edge
	hotkeyCtrl    bool                      // tracks Ctrl key state for hotkey detection
	hotkeyAlt     bool                      // tracks Alt key state for hotkey detection

	// OnActivated runs whenever this capturer transitions from remote control
	// back to local ownership, including its own virtual-edge return path.
	OnActivated func()

	// returnLocal, when set, replaces the X11 recenter + device-isolation "return
	// to local" action. The Wayland portal driver sets this to call portal
	// Release (which both stops capture and warps the local cursor). nil on X11.
	returnLocal func(x, y int32)
}

// trackedDevice is one open /dev/input/event* node.
type trackedDevice struct {
	file    *os.File
	grab    bool // keyboard or pointer: suppress it while the cursor is remote
	grabbed bool // whether the exclusive grab is currently held
}

// New creates a new input capturer.
// Nothing needs releasing here: grabs are owned by the previous Capturer's file
// descriptors, and the kernel dropped them when those descriptors closed.
func New(conn *network.Conn, screen ScreenInfo, edgeSide string) *Capturer {
	return &Capturer{
		conn:       conn,
		screen:     screen,
		active:     true,
		edgeSide:   edgeSide,
		activeEdge: edgeSide, // X11 default; Wayland overrides per crossing
		stopCh:     make(chan struct{}),
		accelMult:  defaultAccelMultiplier,
		canSwitch:  true, // allow first switch immediately
	}
}

// SetActive sets whether this machine currently owns the cursor.
func (c *Capturer) SetActive(active bool) {
	c.mu.Lock()
	if c.active != active {
		slog.Info("cursor ownership changed", "active", active)
	}
	wasActive := c.active
	c.active = active
	shouldEnable := active && !wasActive
	onActivated := c.OnActivated
	if shouldEnable {
		c.switchSent = time.Time{}
		c.lastActivated = time.Now()
		c.canSwitch = false // must move away from local edge before next outbound switch
		c.canReturn = false // must move away from remote edge before next return switch
	}
	c.mu.Unlock()
	// applyIsolation acquires c.mu internally — must be called after unlock.
	// Calling it under the lock caused a deadlock that froze all goroutines.
	if shouldEnable {
		c.recenter()
		c.applyIsolation()
		if onActivated != nil {
			onActivated()
		}
	}
}

// EnterRemoteEdge sets up the virtual-cursor state when control crosses to the
// remote host across the given local edge. perpFrac is the cursor position along
// that edge as a fraction (0..1) — Y for left/right, X for top/bottom. We enter
// switchMargin inside from the return edge so momentum doesn't bounce straight
// back; the perpendicular axis carries the crossing point.
func (c *Capturer) EnterRemoteEdge(edge string, perpFrac float64) {
	if perpFrac < 0 {
		perpFrac = 0
	} else if perpFrac > 1 {
		perpFrac = 1
	}
	perp := int32(perpFrac * normMax)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = false
	c.switchSent = time.Now()
	c.activeEdge = edge
	switch edge {
	case "right":
		c.remoteX, c.remoteY = switchMargin, perp
	case "top":
		c.remoteX, c.remoteY = perp, normMax-switchMargin
	case "bottom":
		c.remoteX, c.remoteY = perp, switchMargin
	default: // left
		c.remoteX, c.remoteY = normMax-switchMargin, perp
	}
	c.accX, c.accY = 0, 0
	c.canReturn = false
}

// EdgeReentry returns a local pixel position just inside the given edge,
// carrying the perpendicular fraction. Used to park the cursor when a modifier-
// gated switch is declined, so it stays on the local screen near where it hit.
func (c *Capturer) EdgeReentry(edge string, perpFrac float64) (x, y int32) {
	const inset = 12
	px := int32(perpFrac * float64(c.screen.Width))
	py := int32(perpFrac * float64(c.screen.Height))
	switch edge {
	case "right":
		return c.screen.Width - inset, py
	case "top":
		return px, inset
	case "bottom":
		return px, c.screen.Height - inset
	default: // left
		return inset, py
	}
}

// NotifyRemoteSwitch tells the remote host it now owns the cursor (the MWB
// MachineSwitched handoff). Besides the formal switch, this is what makes the
// remote pull our clipboard when we've just copied a file/large data (it checks
// for a recent clipboard beat on MachineSwitched). Call it right after we cross
// to the remote.
func (c *Capturer) NotifyRemoteSwitch() {
	pkt := &protocol.Packet{
		Type: protocol.MachineSwitched,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send MachineSwitched failed", "err", err)
	}
}

// FeedEvent injects a normalized input event into the shared forwarding path.
// Used by the Wayland portal driver; the X11 path calls handleEvent directly
// from its evdev readers. Both funnel into the same handleRel/handleKey logic.
func (c *Capturer) FeedEvent(typ, code uint16, value int32) {
	c.handleEvent(inputEvent{Type: typ, Code: code, Value: value})
}

// IsActive returns true if cursor is on this machine.
func (c *Capturer) IsActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

// SafeEntryPosition returns a cursor position inside from the switch edge,
// safe to move to after MachineSwitched without immediately re-triggering the edge.
func (c *Capturer) SafeEntryPosition() (x, y int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// remoteY is normalized 0..normMax; map it onto the local screen height. Zero
	// means no remote position has been tracked yet, so stay mid-screen.
	y = c.screen.Height / 2
	if c.remoteY > 0 {
		y = max(0, min(c.screen.Height-1, int32(int64(c.remoteY)*int64(c.screen.Height)/normMax)))
	}
	inset := entryInset(c.screen.Width)
	switch c.edgeSide {
	case "left":
		x = inset
	case "right":
		x = c.screen.Width - inset
	default:
		x = c.screen.Width / 2
	}
	return x, y
}

// recenter runs before releasing grabbed input on every local return path.
func (c *Capturer) recenter() {
	if c.pointer == nil {
		return
	}
	x, y := c.SafeEntryPosition()
	if err := c.pointer.MoveTo(x, y); err != nil {
		slog.Warn("could not recenter cursor before releasing input", "err", err)
	}
}

// entryInset bounds the shared edge clearance for narrow screens.
func entryInset(width int32) int32 {
	return max(1, min(int32(entryClearance), (width-1)/2))
}

// AcceptsReclaim reports whether a remote NextMachine request is returning
// through the edge this Linux screen actually shares with the remote machine.
func (c *Capturer) AcceptsReclaim(requestX int32) bool {
	c.mu.Lock()
	edgeSide := c.edgeSide
	c.mu.Unlock()

	switch edgeSide {
	case "left":
		return requestX <= reclaimEdgeMargin
	case "right":
		return requestX >= 65535-reclaimEdgeMargin
	default:
		return true
	}
}

// AcceptsActivation reports whether a MachineSwitched notification is
// compatible with the edge this Linux screen shares with the remote. Windows can
// emit MachineSwitched from the remote machine's far edge if its matrix wraps or
// is rotated; that must not bring local control back.
func (c *Capturer) AcceptsActivation() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active {
		return true
	}

	// Accept the hand-back only when our dead-reckoned remote cursor is near the
	// edge it would legitimately return through — the same geometry switchBack
	// uses in afterMotionLocked, but keyed to activeEdge (the edge we crossed in
	// on) rather than raw pixel dimensions we don't track.
	switch c.activeEdge {
	case "right":
		return c.remoteX <= returnEdgeMargin
	case "top":
		return c.remoteY >= normMax-returnEdgeMargin
	case "bottom":
		return c.remoteY <= returnEdgeMargin
	default: // left
		return c.remoteX >= normMax-returnEdgeMargin
	}
}

// SetAccelMultiplier sets the scaling applied to raw evdev deltas before they
// move the remote cursor. Non-positive values are ignored so the default is
// never clobbered by an unset/invalid config value.
func (c *Capturer) SetAccelMultiplier(m float64) {
	if m <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accelMult = m
	slog.Info("cursor acceleration multiplier set", "accel_multiplier", m)
}

// Stop signals the capturer to stop and waits for all goroutines to exit.
//
// Closing the device descriptors is what restores local input: the kernel drops
// every EVIOCGRAB held on a descriptor as it closes. There is deliberately no
// separate release step here, because a release step is something that can be
// skipped — which is exactly how the previous xinput-based teardown could leave
// the machine with no mouse and no keyboard.
func (c *Capturer) Stop() {
	close(c.stopCh)
	// Close all device fds to unblock any goroutines stuck in f.Read().
	// Without this, monitorDevice goroutines block indefinitely and accumulate
	// across reconnect cycles (35 devices × N reconnects = goroutine storm).
	c.mu.Lock()
	c.stopped = true
	for _, d := range c.devices {
		_ = d.file.Close()
	}
	c.devices = nil
	c.mu.Unlock()
	if c.pointer != nil {
		c.pointer.Close()
	}
	c.wg.Wait()
}

// Run starts edge detection polling and evdev monitoring.
// Validates all preconditions before starting any goroutines.
func (c *Capturer) Run() error {
	discover := c.findDevicesFn
	if discover == nil {
		discover = findInputDevices
	}
	devices, err := discover()
	if err != nil {
		return fmt.Errorf("find input devices: %w", err)
	}
	if c.pointer == nil {
		c.pointer, err = newX11Pointer(getDisplay())
		if err != nil {
			return fmt.Errorf("connect to X11 for cursor position: %w", err)
		}
	}
	slog.Info("found input devices", "count", len(devices))

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.pollCursorEdge()
	}()
	for _, d := range devices {
		c.addDevice(d)
	}
	c.mu.Lock()
	targets := 0
	for _, d := range c.devices {
		if d.grab {
			targets++
		}
	}
	c.mu.Unlock()
	slog.Info("classified input devices", "tracked", len(devices), "keyboards_and_pointers", targets)
	return nil
}

// addDevice opens, classifies and starts monitoring one device node. Devices
// that cannot be opened are skipped: /dev/input entries appear before udev has
// applied permissions, and a node can vanish between listing and opening.
func (c *Capturer) addDevice(path string) {
	c.mu.Lock()
	_, known := c.devices[path]
	stopped := c.stopped
	c.mu.Unlock()
	if known || stopped {
		return
	}

	// O_NONBLOCK is what makes Stop() able to finish. Opened blocking, the fd is
	// not registered with Go's poller, a parked read(2) is not interrupted by
	// Close(), and monitorDevice only returns once that device happens to emit
	// an event — which silent nodes (power buttons, audio-jack detect) never do.
	// Stop() then waits forever in wg.Wait(). Non-blocking fds go through the
	// poller, where Close() evicts pending reads, with no added input latency.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	grabbable := isGrabTarget(f)

	c.mu.Lock()
	// Re-check under the lock: Stop() may have run, and a concurrent refresh
	// may have added this same path.
	if c.stopped {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	if _, dup := c.devices[path]; dup {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	if c.devices == nil {
		c.devices = make(map[string]*trackedDevice)
	}
	c.devices[path] = &trackedDevice{file: f, grab: grabbable}
	// wg.Add must happen under the same lock that guards c.stopped, otherwise
	// it can race an in-progress wg.Wait() in Stop().
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		c.monitorDevice(f)
	}()
}

// refreshDevices brings the tracked set in line with what is actually present
// in /dev/input.
//
// Input devices come and go while mwb runs: wireless receivers re-enumerate on
// wake, hubs re-attach, users plug in a second mouse mid-session. A set captured
// once at startup goes stale, and an untracked device is neither forwarded nor
// grabbed — its motion would leak straight to the local display while the cursor
// is on the remote machine.
func (c *Capturer) refreshDevices() {
	discover := c.findDevicesFn
	if discover == nil {
		discover = findInputDevices
	}
	paths, err := discover()
	if err != nil {
		slog.Warn("rescan input devices", "err", err)
		return
	}
	live := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		live[p] = struct{}{}
	}

	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	var gone []*os.File
	for path, d := range c.devices {
		if _, ok := live[path]; !ok {
			gone = append(gone, d.file)
			delete(c.devices, path)
		}
	}
	c.mu.Unlock()

	// Closing releases any grab the kernel still holds on the vanished node and
	// unblocks its monitorDevice goroutine.
	for _, f := range gone {
		_ = f.Close()
	}
	for _, p := range paths {
		c.addDevice(p)
	}
}

// pollCursorEdge checks the actual cursor position and triggers switches.
func (c *Capturer) pollCursorEdge() {
	slog.Info("edge polling started", "edge", c.edgeSide, "screenWidth", c.screen.Width)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	errCount := 0
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			if !c.IsActive() {
				continue
			}
			c.mu.Lock()
			// canSwitch gate handles loop prevention — no time-based cooldown needed
			c.mu.Unlock()
			x, y, err := c.pointer.Position()
			if err != nil {
				errCount++
				if errCount <= 3 {
					slog.Warn("cursor position query failed", "err", err, "count", errCount)
				}
				continue
			}
			if errCount > 0 {
				errCount = 0
			}

			// Track whether cursor has been away from the edge since activation
			// This prevents loops: cursor must move inward first, then back to edge
			c.mu.Lock()
			edgeZone := int32(rearmDistance) // pixels from edge — must move this far inward to re-arm
			switch c.edgeSide {
			case "left":
				if x > edgeZone {
					c.canSwitch = true
				}
			case "right":
				if x < c.screen.Width-edgeZone {
					c.canSwitch = true
				}
			}
			canSwitch := c.canSwitch
			c.mu.Unlock()

			switched := false
			if canSwitch {
				switch c.edgeSide {
				case "left":
					if x <= 1 {
						switched = true
					}
				case "right":
					if x >= c.screen.Width-1 {
						switched = true
					}
				}
			}

			if switched {
				now := time.Now()
				if now.Sub(c.lastSwitch) < 100*time.Millisecond {
					continue
				}
				c.lastSwitch = now

				slog.Info("screen edge hit, switching to remote", "edge", c.edgeSide, "x", x, "y", y)

				// Map local Y to remote entry point (proportional)
				entryY := int32(float64(y) / float64(c.screen.Height) * 65535)

				c.mu.Lock()
				c.active = false
				c.switchSent = time.Now()
				c.edgeY = y
				c.activeEdge = c.edgeSide
				c.accX, c.accY = 0, 0
				// Virtual cursor offset switchMargin from the return edge (normalized
				// 0..normMax space) to give mouse momentum room before a return arms.
				if c.edgeSide == "left" {
					c.remoteX = normMax - switchMargin
				} else {
					c.remoteX = switchMargin
				}
				c.remoteY = int32(float64(y) / float64(c.screen.Height) * normMax)
				entryX := c.remoteX // already in the wire's 0..normMax space
				c.canReturn = false // must move away from return edge first
				c.mu.Unlock()

				// Suppress local input (synchronous — one ioctl per device)
				c.applyIsolation()

				// Formal handoff — also triggers the remote to pull our clipboard.
				c.NotifyRemoteSwitch()

				// Send mouse burst to the entry position on remote
				// Multiple packets help Windows MWB register the switch reliably
				conn := c.conn
				go func() {
					for i := 0; i < 5; i++ {
						mouse := &protocol.Packet{
							Type: protocol.Mouse,
							Src:  conn.MachineID,
							Des:  conn.RemoteID,
						}
						mouse.Mouse.X = entryX
						mouse.Mouse.Y = entryY
						mouse.Mouse.DwFlags = protocol.WM_MOUSEMOVE
						_ = conn.SendPacket(mouse)
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
		}
	}
}

var (
	displayOnce   sync.Once
	cachedDisplay string
)

// DetectDisplay finds the active X11 display and XAUTHORITY, caches the result,
// and sets XAUTHORITY in the process environment if missing.
// Detection order: DISPLAY env var → loginctl session query → X11 socket scan → ":0".
// Safe to call from multiple goroutines; detection runs exactly once.
func DetectDisplay() string {
	return getDisplay()
}

func getDisplay() string {
	displayOnce.Do(func() {
		detect()
	})
	return cachedDisplay
}

func detect() {

	// 1. Check environment variable (explicit override)
	d := os.Getenv("DISPLAY")

	// 2. Ask loginctl for the active graphical session's display
	if d == "" {
		d = detectDisplayFromLoginctl()
	}

	// 3. Scan X11 sockets as last resort
	if d == "" {
		d = detectDisplayFromSockets()
	}

	// 4. Final fallback
	if d == "" {
		d = ":0"
	}

	cachedDisplay = d
	// Set in process environment so all child commands (xrandr, xdotool, xclip) inherit it
	if err := os.Setenv("DISPLAY", d); err != nil {
		slog.Warn("failed to set DISPLAY env", "err", err)
	}
	slog.Info("X11 display detected", "display", d)

	// Also ensure XAUTHORITY is set — xdotool/xclip need it when running as root
	detectAndSetXauthority(d)
}

// detectDisplayFromLoginctl queries loginctl for an active X11 session.
func detectDisplayFromLoginctl() string {
	out, err := exec.Command("loginctl", "list-sessions", "--no-legend").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		sid := fields[0]
		display, err := exec.Command("loginctl", "show-session", sid, "-p", "Display", "--value").Output()
		if err != nil {
			continue
		}
		d := strings.TrimSpace(string(display))
		if d != "" {
			return d
		}
	}
	return ""
}

// detectDisplayFromSockets checks /tmp/.X11-unix/ for active X server sockets.
func detectDisplayFromSockets() string {
	entries, err := os.ReadDir("/tmp/.X11-unix")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "X") {
			return ":" + strings.TrimPrefix(name, "X")
		}
	}
	return ""
}

// detectAndSetXauthority finds the Xauthority file for the given display
// and sets XAUTHORITY in the process environment if not already set.
func detectAndSetXauthority(display string) {
	if os.Getenv("XAUTHORITY") != "" {
		return
	}
	// Common GDM/SDDM paths for UID 1000+ users
	entries, _ := os.ReadDir("/run/user")
	for _, e := range entries {
		// Try GDM path first, then generic .Xauthority
		candidates := []string{
			fmt.Sprintf("/run/user/%s/gdm/Xauthority", e.Name()),
			fmt.Sprintf("/run/user/%s/.Xauthority", e.Name()),
		}
		for _, path := range candidates {
			if _, err := os.Stat(path); err == nil {
				if err := os.Setenv("XAUTHORITY", path); err != nil {
					slog.Warn("failed to set XAUTHORITY env", "err", err)
				} else {
					slog.Info("XAUTHORITY auto-detected", "path", path)
				}
				return
			}
		}
	}
	// Try home directory fallback
	if home := os.Getenv("HOME"); home != "" {
		path := filepath.Join(home, ".Xauthority")
		if _, err := os.Stat(path); err == nil {
			if err := os.Setenv("XAUTHORITY", path); err != nil {
				slog.Warn("failed to set XAUTHORITY env", "err", err)
			} else {
				slog.Info("XAUTHORITY auto-detected", "path", path)
			}
		}
	}
}

// applyIsolation brings the kernel grabs in line with who currently owns the
// cursor: suppressed while the cursor is on the remote machine, live while it
// is local.
//
// Both switch directions land here from different goroutines — pollCursorEdge
// for outbound switches, the network handler via SetActive for returns. The
// desired state is re-derived from c.active *inside* grabMu rather than being
// passed in by the caller. That is what stops a late release belonging to a
// finished switch-back from landing after the grab for the next switch-out and
// leaving local input live while the cursor is on the remote machine, which
// produced a window of dual-cursor movement.
func (c *Capturer) applyIsolation() {
	// The Wayland portal suppresses local input itself; an EVIOCGRAB on top of it
	// would leave local input dead until the process exits.
	if c.returnLocal != nil {
		return
	}
	c.grabMu.Lock()
	defer c.grabMu.Unlock()

	suppress := !c.IsActive()
	if suppress {
		// A device plugged in while the cursor was away still has to be grabbed.
		c.refreshDevices()
	}

	changed, total := c.setIsolation(suppress)
	if changed == 0 {
		return // already in the desired state
	}
	verb := "released"
	if suppress {
		verb = "grabbed"
	}
	slog.Info(verb+" local input devices", "count", changed, "of", total)
}

// setIsolation grabs or releases only the devices not already in that state and
// reports how many changed out of how many were eligible.
//
// Skipping devices already in the target state matters: re-grabbing a device
// this process already holds returns EBUSY, which would otherwise be logged as
// a failure and undercount the result.
func (c *Capturer) setIsolation(grab bool) (changed, total int) {
	c.mu.Lock()
	var pending []*trackedDevice
	for _, d := range c.devices {
		if !d.grab {
			continue
		}
		total++
		if d.grabbed != grab {
			pending = append(pending, d)
		}
	}
	c.mu.Unlock()

	apply := c.setGrabFn
	if apply == nil {
		apply = setGrab
	}
	for _, d := range pending {
		if err := apply(d.file, grab); err != nil {
			slog.Warn("set input isolation", "device", d.file.Name(), "grab", grab, "err", err)
			continue
		}
		c.mu.Lock()
		d.grabbed = grab
		c.mu.Unlock()
		changed++
	}
	return changed, total
}

func findInputDevices() ([]string, error) {
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return nil, err
	}
	var devices []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "event") {
			devices = append(devices, filepath.Join("/dev/input", e.Name()))
		}
	}
	return devices, nil
}

func (c *Capturer) monitorDevice(f *os.File) {
	defer f.Close() //nolint:errcheck
	slog.Debug("monitoring device", "path", f.Name())
	buf := make([]byte, inputEventSize*32)
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}

		n, err := f.Read(buf)
		if err != nil {
			return
		}

		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			ev := parseEvent(buf[off : off+inputEventSize])
			if ev.Type == uint16(evAbsType) {
				c.mu.Lock()
				d := c.devices[f.Name()]
				recoverAbsolute := d != nil && d.grab && d.grabbed
				c.mu.Unlock()
				if !recoverAbsolute {
					continue
				}
			}
			c.handleEvent(ev)
		}
	}
}

func parseEvent(buf []byte) inputEvent {
	return inputEvent{
		Sec:   int64(binary.LittleEndian.Uint64(buf[0:8])),
		Usec:  int64(binary.LittleEndian.Uint64(buf[8:16])),
		Type:  binary.LittleEndian.Uint16(buf[16:18]),
		Code:  binary.LittleEndian.Uint16(buf[18:20]),
		Value: int32(binary.LittleEndian.Uint32(buf[20:24])),
	}
}

func (c *Capturer) handleEvent(ev inputEvent) {
	if c.IsActive() {
		return
	}
	// Suppress during switch grace period
	c.mu.Lock()
	grace := !c.switchSent.IsZero() && time.Since(c.switchSent) < 100*time.Millisecond
	c.mu.Unlock()
	if grace {
		return
	}

	switch ev.Type {
	case uint16(evAbsType):
		// Raw absolute movement cannot be forwarded. Return local control
		// explicitly without altering the normal mouse-switching paths.
		slog.Warn("absolute pointer forwarding is unsupported; restoring local input")
		c.SetActive(true)
	case evRel:
		c.handleRel(ev)
	case evKey:
		c.handleKey(ev)
	}
}

// pick returns down if cond else up — for choosing button DOWN/UP flags.
func pick(cond bool, down, up int32) int32 {
	if cond {
		return down
	}
	return up
}

func (c *Capturer) clampRemoteLocked() {
	if c.remoteX < 0 {
		c.remoteX = 0
	}
	if c.remoteX > normMax {
		c.remoteX = normMax
	}
	if c.remoteY < 0 {
		c.remoteY = 0
	}
	if c.remoteY > normMax {
		c.remoteY = normMax
	}
}

// normPerPx returns how many normalized units one local pixel maps to on each
// axis. Moving the full local screen width thus sweeps the full remote range
// (times accel_multiplier). Guards against a zero screen size.
func (c *Capturer) normPerPx() (x, y float64) {
	w, h := c.screen.Width, c.screen.Height
	if w <= 0 {
		w = 1
	}
	if h <= 0 {
		h = 1
	}
	return float64(normMax) / float64(w), float64(normMax) / float64(h)
}

// addMotionLocked accumulates already-scaled normalized deltas with sub-pixel
// carry and applies them to the virtual cursor. Shared by handleRel (X11,
// per-axis) and FeedMotion (Wayland, combined).
func (c *Capturer) addMotionLocked(dxNorm, dyNorm float64) {
	c.accX += dxNorm
	c.accY += dyNorm
	ix := math.Trunc(c.accX)
	iy := math.Trunc(c.accY)
	c.accX -= ix
	c.accY -= iy
	c.remoteX += int32(ix)
	c.remoteY += int32(iy)
	c.clampRemoteLocked()
}

func (c *Capturer) handleRel(ev inputEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	nppx, nppy := c.normPerPx()
	switch ev.Code {
	case relX:
		c.addMotionLocked(float64(ev.Value)*c.accelMult*nppx, 0)
	case relY:
		c.addMotionLocked(0, float64(ev.Value)*c.accelMult*nppy)
	case relWheel:
		// evdev REL_WHEEL is +1 per notch up; Windows WHEEL_DELTA is +120 up — same
		// direction. Send at the current cursor position so it scrolls the right window.
		c.sendMouseLocked(c.remoteX, c.remoteY, ev.Value*120, protocol.WM_MOUSEWHEEL)
		return
	case relHWheel:
		c.sendMouseLocked(c.remoteX, c.remoteY, ev.Value*120, protocol.WM_MOUSEHWHEEL)
		return
	default:
		return
	}
	c.afterMotionLocked()
}

// FeedWheel forwards a scroll to the remote at the current cursor position.
// Units are Windows WHEEL_DELTA (±120 per notch): vertical>0 scrolls up,
// horizontal>0 scrolls right. Used by the Wayland driver for wheel and touchpad.
func (c *Capturer) FeedWheel(vertical, horizontal int32) {
	if c.IsActive() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if vertical != 0 {
		c.sendMouseLocked(c.remoteX, c.remoteY, vertical, protocol.WM_MOUSEWHEEL)
	}
	if horizontal != 0 {
		c.sendMouseLocked(c.remoteX, c.remoteY, horizontal, protocol.WM_MOUSEHWHEEL)
	}
}

// FeedMotion applies a combined relative motion (both axes at once) and sends a
// single mouse packet. The EI/Wayland source delivers dx and dy together, so
// feeding them as one update avoids the per-axis double-send that stair-steps
// diagonal motion. Sub-pixel deltas are accumulated so slow movement stays smooth.
func (c *Capturer) FeedMotion(dx, dy float64) {
	if c.IsActive() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.switchSent.IsZero() && time.Since(c.switchSent) < 100*time.Millisecond {
		return
	}
	nppx, nppy := c.normPerPx()
	c.addMotionLocked(dx*c.accelMult*nppx, dy*c.accelMult*nppy)
	c.afterMotionLocked()
}

// afterMotionLocked evaluates the return-edge gate and forwards the new cursor
// position. Caller must hold c.mu. Shared by handleRel (per-axis, X11) and
// FeedMotion (combined, Wayland).
func (c *Capturer) afterMotionLocked() {
	// canReturn gate: must move switchMargin away from the entry edge before a
	// return is armed — prevents the initial momentum from bouncing straight back.
	// switchBack fires when the virtual cursor crosses back over that same edge.
	switchBack := false
	switch c.activeEdge {
	case "right":
		if c.remoteX > switchMargin {
			c.canReturn = true
		}
		switchBack = c.canReturn && c.remoteX <= 0
	case "top":
		if c.remoteY < normMax-switchMargin {
			c.canReturn = true
		}
		switchBack = c.canReturn && c.remoteY >= normMax-1
	case "bottom":
		if c.remoteY > switchMargin {
			c.canReturn = true
		}
		switchBack = c.canReturn && c.remoteY <= 0
	default: // left
		if c.remoteX < normMax-switchMargin {
			c.canReturn = true
		}
		switchBack = c.canReturn && c.remoteX >= normMax-1
	}

	// Log virtual position periodically for debugging
	if c.remoteX%2000 == 0 || switchBack {
		slog.Debug("virtual cursor", "x", c.remoteX, "y", c.remoteY, "edge", c.activeEdge, "switchBack", switchBack)
	}

	if switchBack {
		slog.Info("remote edge hit — switching back to local", "edge", c.activeEdge, "remoteX", c.remoteX, "remoteY", c.remoteY)
		entryX, entryY := c.localReentryLocked()
		c.active = true
		onActivated := c.OnActivated
		c.switchSent = time.Time{}
		c.lastActivated = time.Now()
		c.canSwitch = false // block re-trigger until cursor moves away from edge
		c.mu.Unlock()

		if c.returnLocal != nil {
			// Wayland: portal Release stops capture and warps the cursor.
			c.returnLocal(entryX, entryY)
		} else {
			// Move cursor away from edge SYNCHRONOUSLY before releasing the grab.
			// Ordering is load-bearing: release first and in-flight physical mouse
			// motion drives the cursor straight back into the edge, bouncing the
			// switch. Move first, then hand input back.
			c.recenter()
			c.applyIsolation()
		}
		if onActivated != nil {
			onActivated()
		}
		c.mu.Lock()
		return
	}

	// remoteX/remoteY are already in the wire's 0..normMax space — send directly.
	c.sendMouseLocked(c.remoteX, c.remoteY, 0, protocol.WM_MOUSEMOVE)
}

// localReentryLocked maps the virtual cursor back to a local pixel position just
// inside the edge we originally left, carrying the perpendicular coordinate.
func (c *Capturer) localReentryLocked() (x, y int32) {
	const inset = 100
	px := int32(float64(c.remoteX) / normMax * float64(c.screen.Width))
	py := int32(float64(c.remoteY) / normMax * float64(c.screen.Height))
	switch c.activeEdge {
	case "right":
		return c.screen.Width - inset, py
	case "top":
		return px, inset
	case "bottom":
		return px, c.screen.Height - inset
	default: // left
		return inset, py
	}
}

func (c *Capturer) handleKey(ev inputEvent) {
	// Track Ctrl+Alt for hotkey — guarded by c.mu via handleEvent → monitorDevice path.
	// Left/right Ctrl (29, 97) and Left/right Alt (56, 100).
	if ev.Code == 29 || ev.Code == 97 {
		c.hotkeyCtrl = ev.Value == 1
	}
	if ev.Code == 56 || ev.Code == 100 {
		c.hotkeyAlt = ev.Value == 1
	}
	// Ctrl+Alt+Right = force return to Ubuntu
	if ev.Code == 106 && ev.Value == 1 && c.hotkeyCtrl && c.hotkeyAlt {
		if !c.IsActive() {
			slog.Info("hotkey Ctrl+Alt+Right: returning to Ubuntu")
			c.SetActive(true)
			return
		}
	}

	// Mouse buttons (left/right/middle + side buttons X1/X2 for back/forward).
	if ev.Code >= input.BTN_LEFT && ev.Code <= input.BTN_EXTRA {
		if !c.IsActive() {
			if ev.Value != 0 && ev.Value != 1 {
				return // ignore auto-repeat on buttons
			}
			down := ev.Value == 1
			var flags, wheel int32
			switch ev.Code {
			case input.BTN_LEFT:
				flags = pick(down, protocol.WM_LBUTTONDOWN, protocol.WM_LBUTTONUP)
			case input.BTN_RIGHT:
				flags = pick(down, protocol.WM_RBUTTONDOWN, protocol.WM_RBUTTONUP)
			case input.BTN_MIDDLE:
				flags = pick(down, protocol.WM_MBUTTONDOWN, protocol.WM_MBUTTONUP)
			case input.BTN_SIDE: // X1 (back)
				flags = pick(down, protocol.WM_XBUTTONDOWN, protocol.WM_XBUTTONUP)
				wheel = 0x0001 << 16 // XBUTTON1 in the mouseData high word
			case input.BTN_EXTRA: // X2 (forward)
				flags = pick(down, protocol.WM_XBUTTONDOWN, protocol.WM_XBUTTONUP)
				wheel = 0x0002 << 16 // XBUTTON2 in the mouseData high word
			default:
				return
			}
			// Send at the current virtual cursor position so the click lands where
			// the cursor is, not at (0,0). remoteX/remoteY are already in wire space.
			c.mu.Lock()
			absX, absY := c.remoteX, c.remoteY
			c.mu.Unlock()
			slog.Debug("forwarding mouse button", "code", ev.Code, "down", down, "flags", flags)
			c.sendMouse(absX, absY, wheel, flags)
		}
		return
	}

	// Keyboard
	if c.IsActive() {
		return
	}

	vk, ok := input.KeyCodeToVK(ev.Code)
	if !ok {
		return
	}

	// evdev value: 1 = press, 2 = auto-repeat, 0 = release. Forward repeats as
	// keydowns — an injected key does not auto-repeat on Windows, so a held key
	// only repeats if we resend the press (mirrors MWB's own keyboard hook,
	// which emits a WM_KEYDOWN per hardware repeat).
	var dwFlags int32
	if ev.Value == 0 {
		dwFlags = protocol.LLKHF_UP
	}

	pkt := &protocol.Packet{
		Type: protocol.Keyboard,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	pkt.Keyboard.WVk = vk
	pkt.Keyboard.DwFlags = dwFlags

	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send keyboard failed", "err", err)
	}
}

func (c *Capturer) sendMouse(x, y, wheelDelta, flags int32) {
	pkt := &protocol.Packet{
		Type: protocol.Mouse,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	pkt.Mouse.X = x
	pkt.Mouse.Y = y
	pkt.Mouse.WheelDelta = wheelDelta
	pkt.Mouse.DwFlags = flags

	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send mouse failed", "err", err)
	}
}

// sendMouseLocked sends a mouse packet (caller must hold c.mu).
func (c *Capturer) sendMouseLocked(x, y, wheelDelta, flags int32) {
	pkt := &protocol.Packet{
		Type: protocol.Mouse,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	pkt.Mouse.X = x
	pkt.Mouse.Y = y
	pkt.Mouse.WheelDelta = wheelDelta
	pkt.Mouse.DwFlags = flags

	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send mouse failed", "err", err)
	}
}
