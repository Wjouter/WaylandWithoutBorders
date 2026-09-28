//go:build linux

// Package clipboard implements MWB clipboard sharing between Linux and Windows.
// Text clipboard data is UTF-16 encoded, Deflate compressed, and sent in 48-byte
// chunks as ClipboardText (124) packets, terminated by ClipboardDataEnd (76).
package clipboard

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/network"
	"github.com/lucky-verma/mwb-linux/internal/protocol"
)

const (
	dataSize      = 48 // bytes of clipboard data per 64-byte packet
	pollInterval  = 1 * time.Second
	execTimeout   = 5 * time.Second // max time for any xclip/xsel call
	textTypeSep   = "{4CFF57F7-BEDD-43d5-AE8F-27A61E886F2F}"
	maxInlineSize = 1048576     // 1 MB — max for inline TCP send
	maxRecvBuf    = 2 * 1048576 // 2 MB — max in-flight clipboard receive buffer
	// PowerToys remembers a large/file clipboard beat for 30 seconds and pulls
	// it only when the cursor switches onto the receiving machine. Mirroring
	// that timing avoids downloading every Windows copy immediately.
	remoteClipboardTimeout = 30 * time.Second

	// maxDecompressedSize caps the inflated size of an inbound clipboard payload.
	// maxRecvBuf only bounds the *compressed* bytes; DEFLATE can expand ~1000:1,
	// so without an output cap a few MB of crafted data can inflate to gigabytes
	// and exhaust memory (decompression bomb). 64 MiB accommodates large,
	// high-resolution clipboard images while bounding worst-case allocation.
	maxDecompressedSize = 64 * 1048576
)

var errDecompressedTooLarge = errors.New("decompressed clipboard exceeds size limit")

// Manager handles clipboard synchronization.
type Manager struct {
	// OnFileCopy is invoked when the local clipboard holds a file selection.
	// File bytes do not travel over the clipboard packet stream, so the actual
	// transfer belongs to the file channel; nil disables file sending.
	OnFileCopy func(paths []string)

	// OnFilePull dials the peer and receives its pending clipboard over a file
	// channel. When set, HandleActivation tries it before falling back to asking
	// the peer to connect back; nil keeps the ask-only behavior.
	OnFilePull func() error

	conn        *network.Conn
	display     string
	lastHash    string     // hash of last clipboard content we sent
	sendMu      sync.Mutex // serializes sendText/sendImage so their packet sequences never interleave on the wire
	mu          sync.Mutex
	recvBuf     bytes.Buffer // accumulates incoming clipboard chunks
	receiving   bool
	recvIsImage bool
	justSet     time.Time // when we last set clipboard from remote — suppress re-send
	pendingPull uint32    // remote ID whose large/file clipboard is waiting
	pendingAt   time.Time // when the pending Clipboard beat arrived
	stopCh      chan struct{}
	wg          sync.WaitGroup // tracks pollClipboard goroutine for clean shutdown

	// Inbound files are private clipboard backing storage, not downloads. The
	// file manager copies from this hidden path only when the user pastes.
	fileMu           sync.Mutex
	stageRoot        string
	setFileClipboard func(string) error
}

// NewManager creates a clipboard manager.
func NewManager(conn *network.Conn, display string) *Manager {
	m := &Manager{
		conn:    conn,
		display: display,
		stopCh:  make(chan struct{}),
	}
	m.stageRoot = defaultStageRoot()
	m.setFileClipboard = m.setLocalFileClipboard
	return m
}

// Start begins monitoring the local clipboard for changes.
func (m *Manager) Start() {
	// A connection/restart is not a clipboard change. Baseline the selection
	// already owned by Linux so it is not pushed to Windows as if the user had
	// just copied it. Only changes observed after Start are transmitted.
	m.seedLocalClipboardHash()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.pollClipboard()
	}()
	slog.Info("clipboard sharing enabled")
}

// Stop stops clipboard monitoring and waits for the goroutine to exit.
func (m *Manager) Stop() {
	close(m.stopCh)
	m.wg.Wait()
}

// HandlePacket processes incoming clipboard packets.
func (m *Manager) HandlePacket(pkt *protocol.Packet) {
	switch pkt.Type {
	case protocol.ClipboardText, protocol.ClipboardImage:
		m.clearPendingRemoteClipboard()
		m.handleChunk(pkt)
	case protocol.ClipboardDataEnd:
		m.handleEnd(pkt)
	case protocol.Clipboard:
		m.rememberRemoteClipboard(pkt)
	case protocol.ClipboardAsk:
		slog.Debug("clipboard ask received — sending current clipboard")
		go m.sendClipboard()
	default:
		slog.Debug("unhandled clipboard packet", "type", pkt.Type)
	}
}

// rememberRemoteClipboard records MWB's clipboard beat without pulling it yet.
//
// PowerToys sends a beat only when the clipboard content is not already sent
// inline: usually a copied file or text/image larger than its inline threshold.
// Official MWB does not answer here. It remembers the source for 30 seconds and
// asks only when the cursor switches to the receiving machine.
func (m *Manager) rememberRemoteClipboard(beat *protocol.Packet) {
	remoteID := beat.Src
	if remoteID == 0 && m.conn != nil {
		remoteID = m.conn.RemoteID
	}
	if remoteID == 0 {
		slog.Warn("clipboard beat has no resolvable source")
		return
	}

	m.mu.Lock()
	m.pendingPull = remoteID
	m.pendingAt = time.Now()
	m.mu.Unlock()
	slog.Info("remote clipboard waiting for Linux activation", "remoteID", remoteID)
}

// HandleActivation pulls the pending remote clipboard when the cursor arrives
// on Linux. This is the same trigger PowerToys uses for large clipboard data.
func (m *Manager) HandleActivation() {
	m.mu.Lock()
	remoteID := m.pendingPull
	pendingAt := m.pendingAt
	m.pendingPull = 0
	m.pendingAt = time.Time{}
	m.mu.Unlock()

	if remoteID == 0 {
		return
	}
	if time.Since(pendingAt) > remoteClipboardTimeout {
		slog.Debug("pending remote clipboard expired", "remoteID", remoteID)
		return
	}
	if m.OnFilePull != nil {
		// Dial out rather than wait: the peer's connect-back needs a route to us
		// that it may not have, and nothing arrives if it fails.
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			err := m.OnFilePull()
			if err == nil {
				return
			}
			slog.Warn("pulling remote clipboard failed, asking the peer to connect back", "remoteID", remoteID, "err", err)
			m.askRemoteClipboard(remoteID)
		}()
		return
	}
	m.askRemoteClipboard(remoteID)
}

// askRemoteClipboard asks the peer to open a file channel back to us.
func (m *Manager) askRemoteClipboard(remoteID uint32) {
	if m.conn == nil {
		slog.Warn("cannot request remote clipboard without a control connection")
		return
	}

	ask := &protocol.Packet{
		Type:       protocol.ClipboardAsk,
		Src:        m.conn.MachineID,
		Des:        remoteID,
		PostAction: protocol.PostActionOther,
	}
	ask.SetMachineName(m.conn.LocalName)
	if err := m.conn.SendPacket(ask); err != nil {
		slog.Error("request remote clipboard failed", "remoteID", remoteID, "err", err)
		return
	}
	slog.Info("requested remote clipboard over file channel", "remoteID", remoteID)
}

func (m *Manager) clearPendingRemoteClipboard() {
	m.mu.Lock()
	m.pendingPull = 0
	m.pendingAt = time.Time{}
	m.mu.Unlock()
}

// seedLocalClipboardHash records the current selection without sending it.
// PowerToys reacts to clipboard-change events, not whatever happened to be on
// a peer's clipboard when a TCP connection was established.
func (m *Manager) seedLocalClipboardHash() {
	var hash string
	if m.OnFileCopy != nil {
		if paths := m.getLocalFileClipboard(); len(paths) > 0 {
			hash = "file:" + strings.Join(paths, "\x00")
		}
	}
	if hash == "" {
		if imgData := m.getLocalImageClipboard(); imgData != nil {
			hash = fmt.Sprintf("img:%d", len(imgData))
		}
	}
	if hash == "" {
		if text := m.getLocalClipboard(); text != "" {
			hash = fmt.Sprintf("%d:%s", len(text), text[:min(100, len(text))])
		}
	}

	m.mu.Lock()
	// Incoming clipboard data cannot normally race Start (the receive loop has
	// not begun), but do not overwrite it if a caller uses Manager differently.
	if m.lastHash == "" {
		m.lastHash = hash
	}
	m.mu.Unlock()
	slog.Debug("initial Linux clipboard baselined", "hasContent", hash != "")
}

// pollClipboard monitors the local clipboard for changes.
func (m *Manager) pollClipboard() {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			// Don't re-send clipboard we just received from remote
			m.mu.Lock()
			recentlySet := time.Since(m.justSet) < 3*time.Second
			m.mu.Unlock()
			if recentlySet {
				continue
			}

			// A copied file also offers text/plain holding its path, so files
			// must be checked before text or the path gets sent as a string.
			if m.OnFileCopy != nil {
				if paths := m.getLocalFileClipboard(); len(paths) > 0 {
					hash := "file:" + strings.Join(paths, "\x00")
					m.mu.Lock()
					changed := hash != m.lastHash
					if changed {
						m.lastHash = hash
					}
					m.mu.Unlock()
					if changed {
						slog.Info("file clipboard changed, sending to remote", "count", len(paths))
						m.wg.Add(1)
						go func(p []string) {
							defer m.wg.Done()
							m.OnFileCopy(p)
						}(paths)
					}
					continue
				}
			}

			// Check for image clipboard first
			imgData := m.getLocalImageClipboard()
			if imgData != nil {
				hash := fmt.Sprintf("img:%d", len(imgData))
				m.mu.Lock()
				changed := hash != m.lastHash
				if changed {
					m.lastHash = hash
				}
				m.mu.Unlock()
				if changed {
					slog.Info("image clipboard changed, sending to remote", "size", len(imgData))
					m.wg.Add(1)
					go func(d []byte) {
						defer m.wg.Done()
						m.sendImage(d)
					}(imgData)
				}
				continue
			}

			// Check for text clipboard
			text := m.getLocalClipboard()
			if text == "" {
				continue
			}
			hash := fmt.Sprintf("%d:%s", len(text), text[:min(100, len(text))])
			m.mu.Lock()
			changed := hash != m.lastHash
			m.mu.Unlock()
			if !changed {
				continue
			}

			// A rapidly-rewritten source (e.g. dragging a text selection in a
			// terminal, which can push the clipboard several times as the
			// selection grows) can be read mid-update. Confirm it's stable
			// before trusting and sending it; otherwise wait for a later tick
			// once it settles, rather than shipping a torn read.
			time.Sleep(150 * time.Millisecond)
			if m.getLocalClipboard() != text {
				continue
			}

			m.mu.Lock()
			m.lastHash = hash
			m.mu.Unlock()

			slog.Info("clipboard changed, sending to remote", "len", len(text))
			m.wg.Add(1)
			go func(t string) {
				defer m.wg.Done()
				m.sendText(t)
			}(text)
		}
	}
}

// sendClipboard sends the current clipboard to the remote.
func (m *Manager) sendClipboard() {
	text := m.getLocalClipboard()
	if text != "" {
		m.sendText(text)
	}
}

// clipTextPayload formats clipboard text the way the Windows MWB receiver
// expects: "TXT" + text + separator. The trailing GUID separator is required,
// not cosmetic. The receiver reads its whole decompress buffer, and .NET's
// DeflateStream leaves replayed window bytes just past the real data; the
// separator makes those bytes a trailing split segment MWB discards
// (Split(TEXT_TYPE_SEP, RemoveEmptyEntries)) rather than appending them to the
// pasted text. Without it, pasting yields the text with a garbage suffix. This
// is why MWB's own multi-format payloads stay clean.
func clipTextPayload(text string) string {
	return "TXT" + text + textTypeSep
}

// chunkPackets splits compressed clipboard data into 48-byte ClipboardText/
// ClipboardImage packets (last chunk zero-padded, matching MWB) followed by a
// ClipboardDataEnd marker — the full sequence the Windows receiver reads as one
// contiguous run.
func (m *Manager) chunkPackets(data []byte, dataType protocol.PackageType) []*protocol.Packet {
	var pkts []*protocol.Packet
	for offset := 0; offset < len(data); offset += dataSize {
		end := offset + dataSize
		if end > len(data) {
			end = len(data)
		}
		pkt := &protocol.Packet{Type: dataType, Src: m.conn.MachineID, Des: protocol.IDAll}
		pkt.ClipboardData = make([]byte, dataSize) // zero-padded to 48
		copy(pkt.ClipboardData, data[offset:end])
		pkts = append(pkts, pkt)
	}
	endPkt := &protocol.Packet{Type: protocol.ClipboardDataEnd, Src: m.conn.MachineID, Des: protocol.IDAll}
	endPkt.ClipboardData = make([]byte, dataSize)
	return append(pkts, endPkt)
}

// sendText sends text to the remote via ClipboardText packets. The chunk+end
// sequence is sent atomically (see Conn.SendPackets): any packet interleaved
// mid-sequence corrupts the result on the Windows side. Serialized against
// sendImage via sendMu so two clipboard messages can't overlap either.
func (m *Manager) sendText(text string) {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()

	// Deflate compress
	compressed, err := deflateCompress(encodeUTF16LE(clipTextPayload(text)))
	if err != nil {
		slog.Error("clipboard compress failed", "err", err)
		return
	}

	if len(compressed) > maxInlineSize {
		slog.Warn("clipboard too large for inline send", "size", len(compressed))
		return
	}

	if err := m.conn.SendPackets(m.chunkPackets(compressed, protocol.ClipboardText)); err != nil {
		slog.Error("send clipboard text failed", "err", err)
		return
	}
	slog.Info("clipboard sent to remote", "chunks", (len(compressed)+dataSize-1)/dataSize)
}

// handleChunk accumulates a clipboard data chunk.
func (m *Manager) handleChunk(pkt *protocol.Packet) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.receiving {
		m.recvBuf.Reset()
		m.receiving = true
		m.recvIsImage = (pkt.Type == protocol.ClipboardImage)
	}
	if pkt.ClipboardData != nil {
		if m.recvBuf.Len()+len(pkt.ClipboardData) > maxRecvBuf {
			slog.Warn("clipboard receive buffer exceeded limit, dropping stream", "limit", maxRecvBuf)
			m.recvBuf.Reset()
			m.receiving = false
			return
		}
		m.recvBuf.Write(pkt.ClipboardData)
	}
}

// handleEnd processes the complete clipboard data.
func (m *Manager) handleEnd(pkt *protocol.Packet) {
	m.mu.Lock()
	data := make([]byte, m.recvBuf.Len())
	copy(data, m.recvBuf.Bytes())
	isImage := m.recvIsImage
	m.recvBuf.Reset()
	m.receiving = false
	m.mu.Unlock()

	if len(data) == 0 {
		return
	}
	m.handleRemoteData(data, isImage)
}

// HandleFileChannelPayload applies oversized text/image content received over
// the file channel. PowerToys uses the same compressed-text and raw-image
// formats as the control channel; only the transport differs.
func (m *Manager) HandleFileChannelPayload(name string, data []byte) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "image"):
		m.handleRemoteData(data, true)
	case strings.HasPrefix(lower, "text"):
		m.handleRemoteData(data, false)
	default:
		slog.Warn("unknown inline clipboard payload", "name", name, "bytes", len(data))
	}
}

func (m *Manager) handleRemoteData(data []byte, isImage bool) {

	if isImage {
		// Try decompress first, fall back to raw data
		decompressed, err := deflateDecompress(data)
		if err != nil {
			if errors.Is(err, errDecompressedTooLarge) {
				slog.Warn("rejected oversized image clipboard", "err", err, "dataLen", len(data))
				return
			}
			slog.Info("image clipboard not deflate-compressed, using raw data", "dataLen", len(data))
			m.handleImageClipboard(data)
		} else {
			m.handleImageClipboard(decompressed)
		}
		return
	}

	// Text clipboard — always Deflate compressed
	decompressed, err := deflateDecompress(data)
	if err != nil {
		slog.Error("clipboard decompress failed", "err", err, "dataLen", len(data))
		return
	}

	// Decode UTF-16LE, then extract plain text from the multi-format payload.
	plainText := extractClipboardText(decodeUTF16LE(decompressed))
	if plainText == "" {
		return
	}

	// Update our hash so we don't re-send what we just received
	hash := fmt.Sprintf("%d:%s", len(plainText), plainText[:min(100, len(plainText))])
	m.mu.Lock()
	m.lastHash = hash
	m.mu.Unlock()

	// Set local clipboard
	m.setLocalClipboard(plainText)
	m.mu.Lock()
	m.justSet = time.Now()
	m.mu.Unlock()
	slog.Info("clipboard text received from remote", "len", len(plainText))
}

// handleImageClipboard processes received image data and sets it to clipboard.
func (m *Manager) handleImageClipboard(data []byte) {
	slog.Info("processing image clipboard", "rawSize", len(data))

	// MWB may send raw BMP data — detect by header
	// BMP starts with "BM", PNG starts with 0x89504E47
	imgData := data
	mimeType := "image/bmp"

	if len(data) > 4 {
		if data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
			mimeType = "image/png"
		} else if data[0] == 'B' && data[1] == 'M' {
			mimeType = "image/bmp"
		} else {
			// Might be raw DIB (no BM header) — add BMP header
			slog.Info("image data doesn't have known header, trying as raw DIB",
				"first4", fmt.Sprintf("%02x %02x %02x %02x", data[0], data[1], data[2], data[3]))
			mimeType = "image/bmp"
		}
	}

	// Feed image bytes on stdin rather than via a temporary file: a predictable
	// /tmp path invites symlink and local clipboard-disclosure attacks.
	// wl-copy on Wayland (xclip would set a stale XWayland selection), xclip on X11.
	setImage := func(mime string) error {
		var args []string
		if onWayland() {
			args = []string{"wl-copy", "--type", mime}
		} else {
			args = []string{"xclip", "-selection", "clipboard", "-t", mime, "-i"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		if !onWayland() {
			cmd.Env = append(os.Environ(), "DISPLAY="+m.display)
		}
		cmd.Stdin = bytes.NewReader(imgData)
		return cmd.Run()
	}
	err := setImage(mimeType)
	if err != nil {
		slog.Error("set image clipboard failed", "err", err, "mime", mimeType, "wayland", onWayland())
		if mimeType != "image/png" {
			if err2 := setImage("image/png"); err2 != nil {
				slog.Error("set image clipboard fallback also failed", "err", err2)
			}
		}
		return
	}

	m.mu.Lock()
	m.justSet = time.Now()
	// Also update lastHash so pollClipboard doesn't re-send after the 3s suppress
	// window expires — without this, the same image echoes back to Windows.
	m.lastHash = fmt.Sprintf("img:%d", len(data))
	m.mu.Unlock()
	slog.Info("clipboard image received from remote", "size", len(data), "mime", mimeType)
}

// getLocalClipboard reads the current clipboard text.
// On Wayland, xclip reads a stale XWayland clipboard, so use wl-paste there.
// Times out after execTimeout to prevent blocking the poll goroutine indefinitely.
func (m *Manager) getLocalClipboard() string {
	cmds := [][]string{
		{"xclip", "-selection", "clipboard", "-o"},
		{"xsel", "--clipboard", "--output"},
	}
	if onWayland() {
		cmds = [][]string{{"wl-paste", "--no-newline"}}
	}
	for _, args := range cmds {
		if out, err := m.runClip(args); err == nil {
			return string(out)
		}
	}
	return ""
}

// setLocalClipboard sets the clipboard text.
// Times out after execTimeout to prevent blocking on a hung xclip/xsel.
func (m *Manager) setLocalClipboard(text string) {
	cmds := [][]string{
		{"xclip", "-selection", "clipboard"},
		{"xsel", "--clipboard", "--input"},
	}
	if onWayland() {
		// --type text/plain is required: without it wl-copy runs xdg-mime on the
		// content to guess a type, and code-like text (e.g. "def ...") gets tagged
		// application/x-ruby and offered as *only* that. Apps requesting
		// text/plain(;charset=utf-8) — Kate, Chromium — then paste nothing.
		// Forcing text/plain makes wl-copy offer the full standard alias set.
		cmds = [][]string{{"wl-copy", "--type", "text/plain"}}
	}
	for _, args := range cmds {
		ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		if !onWayland() {
			cmd.Env = append(os.Environ(), "DISPLAY="+m.display)
		}
		cmd.Stdin = strings.NewReader(text)
		err := cmd.Run()
		cancel()
		if err == nil {
			return
		}
	}
	slog.Error("set clipboard failed", "wayland", onWayland())
}

// getLocalImageClipboard checks if clipboard contains an image and returns it.
func (m *Manager) getLocalImageClipboard() []byte {
	listCmd := []string{"xclip", "-selection", "clipboard", "-t", "TARGETS", "-o"}
	getCmd := []string{"xclip", "-selection", "clipboard", "-t", "image/png", "-o"}
	if onWayland() {
		listCmd = []string{"wl-paste", "--list-types"}
		getCmd = []string{"wl-paste", "--type", "image/png"}
	}
	out, err := m.runClip(listCmd)
	if err != nil || !strings.Contains(string(out), "image/png") {
		return nil
	}
	imgData, err := m.runClip(getCmd)
	if err != nil || len(imgData) == 0 {
		return nil
	}
	return imgData
}

// sendImage sends image data to the remote via ClipboardImage packets.
// Serialized against sendText — see its comment for why.
func (m *Manager) sendImage(data []byte) {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	if len(data) > maxInlineSize {
		slog.Warn("image too large for inline send", "size", len(data))
		return
	}

	if err := m.conn.SendPackets(m.chunkPackets(data, protocol.ClipboardImage)); err != nil {
		slog.Error("send image failed", "err", err)
		return
	}
	slog.Info("image clipboard sent to remote", "chunks", (len(data)+dataSize-1)/dataSize)
}

// extractClipboardText pulls plain text out of MWB's multi-format clipboard
// payload: sections "TXT"/"RTF"/"HTM" each followed by textTypeSep (see the
// Windows sender in FormHelper.GetClipboardText). Plain text is preferred, but
// rich apps (IDEs) sometimes send only RTF+HTML with no TXT section — so fall
// back to stripping HTML, then RTF, rather than dumping the raw marked-up blob
// onto the clipboard.
func extractClipboardText(raw string) string {
	var txt, rtf, htm string
	seen := false
	for _, part := range strings.Split(raw, textTypeSep) {
		switch {
		case strings.HasPrefix(part, "TXT"):
			txt, seen = part[3:], true
		case strings.HasPrefix(part, "RTF"):
			rtf, seen = part[3:], true
		case strings.HasPrefix(part, "HTM"):
			htm, seen = part[3:], true
		}
	}
	if txt != "" {
		return txt
	}
	if htm != "" {
		if s := strings.TrimSpace(htmlToText(htm)); s != "" {
			return s
		}
	}
	if rtf != "" {
		if s := strings.TrimSpace(rtfToText(rtf)); s != "" {
			return s
		}
	}
	// No recognizable section marker at all: treat as bare plain text from a
	// simple sender. If markers were present but unextractable, return empty
	// rather than pasting the marked-up blob.
	if !seen {
		return raw
	}
	return ""
}

// htmlToText strips a CF_HTML section down to its text: drop the CF_HTML header
// (everything before the first tag), remove tags, and unescape entities.
func htmlToText(h string) string {
	if i := strings.IndexByte(h, '<'); i >= 0 {
		h = h[i:]
	}
	var b strings.Builder
	inTag := false
	for _, r := range h {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return html.UnescapeString(b.String())
}

// rtfToText does a minimal RTF strip: \par/\line become newlines, other control
// words and the font/color tables are dropped, leaving the literal characters.
// ponytail: a naive stripper, not a full RTF parser — good enough to recover the
// pasted text when only RTF is offered; HTML is the primary rich fallback above.
func rtfToText(s string) string {
	var b strings.Builder
	depth, skipGroup := 0, -1
	i := 0
	for i < len(s) {
		c := s[i]
		switch c {
		case '{':
			depth++
			i++
		case '}':
			if skipGroup == depth {
				skipGroup = -1
			}
			depth--
			i++
		case '\\':
			// Control word or symbol.
			j := i + 1
			for j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z')) {
				j++
			}
			word := s[i+1 : j]
			// optional numeric parameter
			for j < len(s) && (s[j] == '-' || (s[j] >= '0' && s[j] <= '9')) {
				j++
			}
			if j < len(s) && s[j] == ' ' {
				j++ // a single trailing space delimits the control word
			}
			switch word {
			case "par", "line":
				b.WriteByte('\n')
			case "tab":
				b.WriteByte('\t')
			case "fonttbl", "colortbl", "stylesheet", "pict", "object", "info":
				skipGroup = depth // skip this whole group's contents
			}
			if word == "" && i+1 < len(s) { // control symbol like \' or \~
				i += 2
				continue
			}
			i = j
		default:
			if skipGroup == -1 && c != '\r' && c != '\n' {
				b.WriteByte(c)
			}
			i++
		}
	}
	return b.String()
}

// encodeUTF16LE encodes a Go string to UTF-16LE bytes.
func encodeUTF16LE(s string) []byte {
	var buf bytes.Buffer
	for _, r := range s {
		if r > 0xFFFF {
			// Surrogate pair for supplementary characters
			r -= 0x10000
			hi := uint16(0xD800 + (r>>10)&0x3FF)
			lo := uint16(0xDC00 + r&0x3FF)
			_ = binary.Write(&buf, binary.LittleEndian, hi)
			_ = binary.Write(&buf, binary.LittleEndian, lo)
		} else {
			_ = binary.Write(&buf, binary.LittleEndian, uint16(r))
		}
	}
	return buf.Bytes()
}

// decodeUTF16LE decodes UTF-16LE bytes to a Go string.
func decodeUTF16LE(b []byte) string {
	if len(b)%2 != 0 {
		b = b[:len(b)-1]
	}
	var runes []rune
	for i := 0; i < len(b); i += 2 {
		u := uint16(b[i]) | uint16(b[i+1])<<8
		if u == 0 {
			break // null terminator
		}
		if u >= 0xD800 && u <= 0xDBFF && i+2 < len(b) {
			// High surrogate
			lo := uint16(b[i+2]) | uint16(b[i+3])<<8
			if lo >= 0xDC00 && lo <= 0xDFFF {
				r := rune((uint32(u)-0xD800)*0x400 + (uint32(lo) - 0xDC00) + 0x10000)
				runes = append(runes, r)
				i += 2
				continue
			}
		}
		runes = append(runes, rune(u))
	}
	return string(runes)
}

// deflateCompress compresses data using Deflate.
func deflateCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// deflateDecompress decompresses Deflate data, refusing output larger than
// maxDecompressedSize to guard against decompression bombs.
func deflateDecompress(data []byte) ([]byte, error) {
	return deflateDecompressLimit(data, maxDecompressedSize)
}

func deflateDecompressLimit(data []byte, limit int64) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(data))
	defer r.Close() //nolint:errcheck
	// Read one byte past the limit so we can detect an over-limit stream.
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > limit {
		return nil, fmt.Errorf("%w: %d bytes", errDecompressedTooLarge, limit)
	}
	return out, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// onWayland reports whether to use wl-clipboard instead of xclip.
func onWayland() bool { return os.Getenv("WAYLAND_DISPLAY") != "" }

// runClip runs a clipboard tool with the timeout, targeting X11 only off Wayland.
func (m *Manager) runClip(args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if !onWayland() {
		cmd.Env = append(os.Environ(), "DISPLAY="+m.display)
	}
	return cmd.Output()
}
