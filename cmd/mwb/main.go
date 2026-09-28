// cmd/mwb/main.go
package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/capture"
	"github.com/lucky-verma/mwb-linux/internal/clipboard"
	"github.com/lucky-verma/mwb-linux/internal/config"
	"github.com/lucky-verma/mwb-linux/internal/filetransfer"
	"github.com/lucky-verma/mwb-linux/internal/input"
	"github.com/lucky-verma/mwb-linux/internal/network"
)

// version is stamped at release time via -ldflags "-X main.version=...".
// Builds made outside the release pipeline report "dev".
var version = "dev"

// fileDialTimeout bounds connection setup for an outbound file copy. It matches
// the control connection's dial timeout: the file channel reaches the same
// peer on its adjacent clipboard port, so a reachable peer answers promptly.
const fileDialTimeout = 10 * time.Second

// runSubcommand handles the verb form (`mwb update`, `mwb version`) and reports
// whether it consumed the invocation. Subcommands are dispatched before
// flag.Parse so they can own their own flag set.
func runSubcommand() bool {
	if len(os.Args) < 2 {
		return false
	}
	switch os.Args[1] {
	case "version", "--version", "-version":
		fmt.Println("mwb", version)
		return true

	case "update":
		// selfupdate installs upstream's prebuilt default (X11-only) release, which
		// would silently replace a Wayland build. This fork ships no releases.
		fmt.Fprintln(os.Stderr, "mwb update is disabled in this fork; rebuild from source: git pull && make install-wayland")
		os.Exit(1)
	}
	return false
}

func main() {
	// `mwb gui` launches the local web configuration UI instead of the daemon.
	if len(os.Args) > 1 && os.Args[1] == "gui" {
		runGUI(os.Args[2:])
		return
	}
	if runSubcommand() {
		return
	}

	configPath := flag.String("config", "", "path to config.toml")
	debug := flag.Bool("debug", false, "enable debug logging")
	edgeSide := flag.String("edge", "", "screen edge to switch: left or right (overrides config)")
	bidirectional := flag.Bool("bidi", false, "enable bidirectional input (send local input to remote)")
	noClipboard := flag.Bool("no-clipboard", false, "disable clipboard sharing (overrides config)")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	if *configPath == "" {
		home, _ := os.UserHomeDir()
		*configPath = filepath.Join(home, ".config", "mwb", "config.toml")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		fmt.Fprintf(os.Stderr, "\nCreate config at %s with:\n\n", *configPath)
		fmt.Fprintf(os.Stderr, "  host = \"192.168.1.100\"\n  key = \"YourSecurityKey\"\n  name = \"linux\"\n\n")
		os.Exit(1)
	}

	// Apply config defaults for flags not explicitly set on the command line.
	// This allows config.toml to set edge/remote dims without requiring CLI flags.
	if *edgeSide == "" {
		*edgeSide = cfg.Edge
	}
	if *edgeSide == "" {
		*edgeSide = "right" // final fallback
	}

	// Bidirectional turns on if either the flag or config requests it, so the
	// GUI can toggle it via config without editing the systemd unit.
	bidi := *bidirectional || cfg.Bidirectional

	// Clipboard runs by default. Either config (clipboard = false) or the
	// --no-clipboard flag disables it; the flag wins over config.
	clipboardEnabled := cfg.ClipboardEnabled() && !*noClipboard
	keyboardLayout := input.ResolveKeyboardLayout(cfg.KeyboardLayout)

	// PowerToys 0.101 changed the stream encryption. Pick the scheme before any
	// connection is attempted.
	network.SetLegacyCrypto(cfg.LegacyCryptoEnabled())
	if cfg.LegacyCryptoEnabled() {
		slog.Warn("legacy_crypto is set: using the stream encryption PowerToys used before 0.101")
	}

	slog.Debug("debug logging enabled")
	slog.Info("mwb starting", "host", cfg.Host, "port", cfg.MessagePort(), "name", cfg.Name, "bidirectional", bidi, "edge", *edgeSide, "clipboard", clipboardEnabled, "keyboard_layout", keyboardLayout)

	mouse, err := input.CreateVirtualMouse("mwb-mouse")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating virtual mouse: %v\n", err)
		fmt.Fprintln(os.Stderr, "Setup required:")
		fmt.Fprintln(os.Stderr, "  1. sudo modprobe uinput")
		fmt.Fprintln(os.Stderr, "  2. echo 'uinput' | sudo tee /etc/modules-load.d/uinput.conf")
		fmt.Fprintln(os.Stderr, "  3. echo 'KERNEL==\"uinput\", GROUP=\"input\", MODE=\"0660\"' | sudo tee /etc/udev/rules.d/99-uinput.rules")
		fmt.Fprintln(os.Stderr, "  4. sudo udevadm control --reload-rules && sudo udevadm trigger /dev/uinput")
		fmt.Fprintln(os.Stderr, "  5. Ensure your user is in the 'input' group: sudo usermod -aG input $USER")
		fmt.Fprintln(os.Stderr, "Ensure your user is in the 'input' group: sudo usermod -aG input $USER")
		os.Exit(1)
	}
	defer func() { _ = mouse.Close() }()

	keyboard, err := input.CreateVirtualKeyboard("mwb-keyboard")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating virtual keyboard: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = keyboard.Close() }()

	slog.Info("virtual input devices created")

	handler := &network.Handler{
		Mouse:             mouse,
		Keyboard:          keyboard,
		InboundMultiplier: cfg.InboundMultiplier,
		KeyboardLayout:    keyboardLayout,
	}

	// File transfer runs on its own connection. A nil handler leaves inbound
	// file connections rejected and stops the clipboard from offering to send.
	var activeClip atomic.Pointer[clipboard.Manager]
	var activeMachineID atomic.Uint32
	var onFile network.InboundFile
	if cfg.FileTransferEnabled() {
		maxFile := cfg.MaxFileSize
		slog.Info("file transfer enabled", "mode", "clipboard staging", "max_bytes", filetransfer.EffectiveMaxSize(maxFile))
		onFile = func(c *network.Conn, push bool) {
			if !push {
				slog.Warn("peer opened a pull file channel, but no outbound clipboard was requested")
				return
			}
			clipMgr := activeClip.Load()
			if clipMgr == nil {
				slog.Warn("rejecting inbound clipboard payload: clipboard manager unavailable")
				return
			}
			_, err := clipMgr.HandleFileChannel(c.Reader(), maxFile)
			if err != nil {
				slog.Error("inbound file transfer failed", "err", err)
			}
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Start TCP server to accept incoming connections from Windows MWB.
	// Only the configured host (cfg.Host) is accepted as an inbound peer.
	serverStop := make(chan struct{})
	incomingCh, err := network.ListenAndAccept(cfg.MessagePort(), cfg.Key, cfg.Name, cfg.Host, onFile, serverStop)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error starting listener: %v\n", err)
		fmt.Fprintln(os.Stderr, "Is another mwb instance already running?")
		os.Exit(1)
	}
	defer close(serverStop)

	// Inbound file transfers arrive on the clipboard port, not the control one.
	// MWB dials skClipboardServer for them, so a client that only listens on
	// the control port is never offered a file.
	if onFile != nil {
		if err := network.ListenFileChannel(cfg.ClipboardPort(), cfg.Key, cfg.Name, cfg.Host, activeMachineID.Load, onFile, serverStop); err != nil {
			slog.Error("inbound file transfers disabled", "port", cfg.ClipboardPort(), "err", err)
		}
	}

	go func() {
		for {
			// Race: try outbound connect AND accept inbound — first one wins
			addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.MessagePort()))
			slog.Info("connecting", "addr", addr)

			connectStop := make(chan struct{})
			outgoingCh := network.ConnectWithRetry(
				addr,
				cfg.Key,
				cfg.Name,
				10*time.Second,
				time.Second,
				connectStop,
			)

			// Wait for either outbound or inbound connection
			var conn *network.Conn
			select {
			case conn = <-outgoingCh:
				slog.Info("connected (outbound)", "remote", conn.RemoteName)
			case conn = <-incomingCh:
				slog.Info("connected (inbound)", "remote", conn.RemoteName)
			}
			close(connectStop)
			activeMachineID.Store(conn.MachineID)
			handler.OnBecameActive = nil
			handler.OnActivated = nil
			handler.OnReclaimed = nil

			// Start clipboard sharing on the auto-detected display unless disabled.
			var clipMgr *clipboard.Manager
			if clipboardEnabled {
				clipMgr = clipboard.NewManager(conn, capture.DetectDisplay())
				if cfg.FileTransferEnabled() {
					// A copied file is what the clipboard poll notices, but the
					// bytes travel over their own connection rather than the
					// clipboard packet stream.
					sender := network.FileSender{
						// The clipboard port, not addr: that one is the
						// control channel and MWB answers it with a Handshake.
						Addr:        net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.ClipboardPort())),
						SecurityKey: cfg.Key,
						MachineName: cfg.Name,
						MachineID:   conn.MachineID,
						MaxSize:     cfg.MaxFileSize,
						DialTimeout: fileDialTimeout,
					}
					clipMgr.OnFileCopy = func(paths []string) {
						if err := sender.Send(paths); err != nil {
							slog.Error("outbound file copy failed", "err", err)
						}
					}
				}
				if cfg.FileTransferEnabled() {
					// Windows -> Linux: dial its clipboard port to pull the file,
					// as MWB's own GetRemoteClipboard does, instead of waiting for
					// it to connect back (it never does when it cannot route to us).
					puller := network.FilePuller{
						Addr:        net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.ClipboardPort())),
						SecurityKey: cfg.Key,
						MachineName: cfg.Name,
						MachineID:   conn.MachineID,
						DialTimeout: fileDialTimeout,
					}
					clipMgr.OnFilePull = func() error {
						return puller.Pull(func(r io.Reader) error {
							_, err := clipMgr.HandleFileChannel(r, cfg.MaxFileSize)
							return err
						})
					}
				}
				handler.Clipboard = clipMgr
				activeClip.Store(clipMgr)
				clipMgr.Start()
				// PowerToys delays large/file clipboard retrieval until the cursor
				// switches to the receiving machine. Do the same on Linux instead
				// of downloading every Windows copy immediately.
				handler.OnBecameActive = clipMgr.HandleActivation
			}

			// Start bidirectional capture if enabled. On Wayland the X11
			// xdotool/xinput path can't work, so use the InputCapture portal driver.
			var cap *capture.Capturer
			var capStop func()
			if bidi && isWayland() {
				edges := cfg.EnabledEdges()
				if len(edges) == 0 {
					slog.Info("edge switching disabled (edges = none); not capturing")
				} else if c, stop, err := capture.RunWayland(conn, handler, *edgeSide, edges, cfg.SwitchModifier, cfg.AccelMultiplier); err != nil {
					slog.Error("wayland capture start failed", "err", err)
				} else {
					cap, capStop = c, stop
					if clipMgr != nil {
						// Portal Release returns the cursor locally without a network
						// activation packet, so notify the clipboard directly.
						cap.OnActivated = clipMgr.HandleActivation
					}
				}
			} else if bidi {
				screen := capture.GetScreenSizeXrandr()
				slog.Info("screen detected", "width", screen.Width, "height", screen.Height)

				cap = capture.New(conn, screen, *edgeSide)
				if clipMgr != nil {
					// Capturer can return the cursor locally when its virtual remote
					// position reaches the shared edge; no network activation packet
					// exists on that path, so it must notify the clipboard directly.
					cap.OnActivated = clipMgr.HandleActivation
				}
				// Cursor speed: the only acceleration knob lives here (Windows
				// applies none of its own), so honor the configured multiplier.
				cap.SetAccelMultiplier(cfg.AccelMultiplier)
				handler.ShouldReclaim = func(requestX, _ int32, _ int32) bool {
					return cap.AcceptsReclaim(requestX)
				}
				handler.ShouldActivate = cap.AcceptsActivation

				// Recenter at the configured edge before releasing input.
				handler.OnActivated = func() { cap.SetActive(true) }
				handler.OnReclaimed = func() { cap.SetActive(true) }

				if err := cap.Run(); err != nil {
					slog.Error("capture start failed", "err", err)
				} else {
					slog.Info("bidirectional capture enabled", "edge", *edgeSide)
				}
			}

			if err := network.ReceiveLoop(conn, handler); err != nil {
				slog.Error("receive loop error", "err", err)
			}

			// The link just dropped — release any key still held from an
			// in-flight keypress so a modifier doesn't stay stuck down.
			handler.ReleaseHeldKeys()

			// Stop capture first — prevents in-flight SendPacket after conn.Close()
			if capStop != nil {
				capStop() // Wayland: tears down the portal + libei
			} else if cap != nil {
				cap.Stop()
			}

			if clipMgr != nil {
				activeClip.CompareAndSwap(clipMgr, nil)
				clipMgr.Stop() // waits for goroutine via WaitGroup
			}
			activeMachineID.CompareAndSwap(conn.MachineID, 0)

			_ = conn.Close()
			slog.Info("disconnected, reconnecting")
		}
	}()

	sig := <-sigCh
	slog.Info("shutting down", "signal", sig)
}

// isWayland reports whether we're running under a Wayland session, in which
// case the X11 xdotool/xinput bidi path won't work and we use the portal driver.
//
// Env vars alone are unreliable: a --user service can start with a sparse
// environment (only DISPLAY=:0 from XWayland) before the session imports
// WAYLAND_DISPLAY, and would then wrongly take the X11 path. So also probe for a
// live Wayland socket in XDG_RUNTIME_DIR. Failing toward Wayland is the safe
// choice — a portal error just disables capture, whereas the X11 path can grab
// input and lock the session.
func isWayland() bool {
	if os.Getenv("XDG_SESSION_TYPE") == "wayland" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return true
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		if socks, _ := filepath.Glob(filepath.Join(dir, "wayland-[0-9]*")); len(socks) > 0 {
			return true
		}
	}
	return false
}
