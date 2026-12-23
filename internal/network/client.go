// internal/network/client.go
package network

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/protocol"
)

const (
	handshakeTimeout      = 10 * time.Second
	peerResolutionTimeout = 3 * time.Second
	maxPendingHandshakes  = 4
)

// Conn represents an established, encrypted MWB connection.
type Conn struct {
	raw        net.Conn
	stream     *protocol.Stream
	magic      uint32
	MachineID  uint32
	RemoteID   uint32
	LocalName  string
	RemoteName string
	nextID     atomic.Int32
	sendMu     sync.Mutex   // guards stream writes — the record counter is not goroutine-safe
	lastRecv   atomic.Int64 // UnixNano of the last packet read from the peer
}

// Cached magic value: it costs 50k SHA-512 rounds, so compute it once per key.
var (
	keyMu    sync.Mutex
	keyCache struct {
		secret string
		magic  uint32
		ok     bool
	}
)

func getCachedMagic(securityKey string) uint32 {
	keyMu.Lock()
	defer keyMu.Unlock()
	if !keyCache.ok || keyCache.secret != securityKey {
		keyCache.secret, keyCache.magic, keyCache.ok = securityKey, protocol.Get24BitHash(securityKey), true
	}
	return keyCache.magic
}

// newSecureStream configures TCP options and opens the authenticated stream.
// It stops before the handshake, because the file-transfer channel shares this
// prefix but continues differently: it sends a raw Clipboard/ClipboardPush DATA
// struct where the control channel sends a stamped Handshake packet.
func newSecureStream(raw net.Conn, securityKey, machineName string, isClient bool, channel protocol.Channel, timeout time.Duration) (*Conn, error) {
	if timeout <= 0 {
		timeout = handshakeTimeout
	}
	if err := raw.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("set handshake deadline: %w", err)
	}

	magic := getCachedMagic(securityKey)

	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(10 * time.Second)
		// Match OG MWB: 320KB send/recv buffers (default is ~16KB)
		_ = tc.SetWriteBuffer(320 * 1024)
		_ = tc.SetReadBuffer(320 * 1024)
	}

	stream, err := protocol.OpenStream(raw, securityKey, isClient, channel)
	if err != nil {
		return nil, fmt.Errorf("secure stream: %w", err)
	}

	// Generate a machine ID from random data
	var id [4]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("rand: %w", err)
	}
	machineID := binary.BigEndian.Uint32(id[:])
	if machineID == 0 || machineID == 255 {
		machineID = 1
	}

	c := &Conn{
		raw:       raw,
		stream:    stream,
		magic:     magic,
		MachineID: machineID,
		LocalName: machineName,
	}
	c.lastRecv.Store(time.Now().UnixNano())
	// PowerToys drops packets whose ID it saw recently, across connections, so
	// numbering must not restart at 1 on every reconnect.
	c.nextID.Store(int32(machineID >> 2))

	return c, nil
}

// setupConn establishes the control connection: secure stream, then handshake.
// Outbound connections always take this path.
func setupConn(raw net.Conn, securityKey, machineName string, timeout time.Duration) (*Conn, error) {
	c, err := newSecureStream(raw, securityKey, machineName, true, protocol.MessageChannel, timeout)
	if err != nil {
		return nil, err
	}
	if err := c.finishControlSetup(machineName); err != nil {
		return nil, err
	}
	return c, nil
}

// finishControlSetup completes a control connection once the secure stream
// exists.
func (c *Conn) finishControlSetup(machineName string) error {
	if err := c.doHandshake(machineName); err != nil {
		return fmt.Errorf("handshake: %w", err)
	}

	// Send initial heartbeat to trigger device registration on the server
	hb := &protocol.Packet{
		Type: protocol.HeartbeatEx,
		Src:  c.MachineID,
		Des:  protocol.IDAll,
	}
	hb.SetMachineName(machineName)
	if err := c.SendPacket(hb); err != nil {
		return fmt.Errorf("send heartbeat: %w", err)
	}
	if err := c.raw.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear handshake deadline: %w", err)
	}

	return nil
}

// Connect establishes a TCP connection, performs IV exchange and handshake.
func Connect(addr, securityKey, machineName string, timeout time.Duration) (*Conn, error) {
	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	conn, err := setupConn(raw, securityKey, machineName, timeout)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// ConnectWithRetry keeps trying an outbound connection until one succeeds or
// stop is closed. The returned channel is intentionally unbuffered: if an
// inbound connection wins the race, closing stop guarantees that a concurrent
// outbound connection is closed instead of being left queued and leaked.
func ConnectWithRetry(
	addr, securityKey, machineName string,
	timeout, retryDelay time.Duration,
	stop <-chan struct{},
) <-chan *Conn {
	return connectWithRetry(stop, retryDelay, func() (*Conn, error) {
		return Connect(addr, securityKey, machineName, timeout)
	})
}

func connectWithRetry(
	stop <-chan struct{},
	retryDelay time.Duration,
	connect func() (*Conn, error),
) <-chan *Conn {
	connCh := make(chan *Conn)

	go func() {
		defer close(connCh)

		for {
			conn, err := connect()
			if err == nil {
				select {
				case connCh <- conn:
				case <-stop:
					_ = conn.Close()
				}
				return
			}

			slog.Debug("outbound connect failed; retrying", "err", err, "delay", retryDelay)
			timer := time.NewTimer(retryDelay)
			select {
			case <-timer.C:
			case <-stop:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			}
		}
	}()

	return connCh
}

// resolveAllowedPeer resolves the configured host once when the listener
// starts. Keeping DNS out of the accept loop prevents untrusted connection
// attempts from triggering repeated blocking lookups.
func resolveAllowedPeer(allowedHost string) ([]net.IP, error) {
	if allowedHost == "" {
		return nil, fmt.Errorf("configured host is empty")
	}
	if ip := net.ParseIP(allowedHost); ip != nil {
		return []net.IP{ip}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), peerResolutionTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", allowedHost)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses found")
	}
	return ips, nil
}

// isAllowedPeer reports whether addr may attempt the handshake.
//
// Matching the configured host's resolved addresses is the fast path. Beyond
// that, sources on a non-routable network are also allowed to try, because the
// configured peer is a *machine*, not an address, and a machine's other
// addresses cannot be derived from the one that was configured:
//
//	a dual-stack Windows host opens the connection from an IPv6 link-local
//	address that no lookup of its IPv4 will ever return
//	DHCP renewal, a second NIC, Wi-Fi/Ethernet failover and VPN routes all
//	change the source address without changing the peer
//
// Requiring an exact address match therefore rejects the legitimate peer: a
// host configured by its IPv4 address can never match the IPv6 link-local
// address it actually connects from, so every inbound attempt is refused and
// the link flaps between failed accepts and outbound retries.
//
// Globally routable sources are still refused before they can consume handshake
// work, so the internet cannot reach the handshake. The shared key remains the
// authentication control, exactly as before — this widens who may *attempt*
// authentication, never who passes it.
func isAllowedPeer(addr net.Addr, allowedIPs []net.IP) bool {
	// Resolution failed: no configured peer is known, so fail closed.
	if len(allowedIPs) == 0 {
		return false
	}

	remoteIP := remoteIP(addr)
	if remoteIP == nil {
		return false
	}
	for _, allowedIP := range allowedIPs {
		if allowedIP.Equal(remoteIP) {
			return true
		}
	}
	return isLocalNetwork(remoteIP)
}

// remoteIP extracts the IP from a net.Addr, tolerating both *net.TCPAddr and
// the host:port string form.
func remoteIP(addr net.Addr) net.IP {
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		return tcpAddr.IP
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// isLocalNetwork reports whether ip is on a network that is not globally
// routable — RFC1918/ULA private space, or an IPv6 link-local address.
//
// Loopback is deliberately excluded: the peer is another machine, so a
// connection from this host is never the configured peer.
func isLocalNetwork(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// InboundFile handles a peer-initiated file transfer. The connection is
// identical to the control channel up to the IV exchange and distinguished only
// by the first packet it sends. The stream is positioned at the file header
// when this is called, and the connection is closed once it returns.
//
// A real MWB peer opens these against the clipboard port, which ListenFileChannel
// serves; the control listener keeps the same branch so that two Linux clients
// still interoperate over a single port.
//
// A nil handler rejects file connections, which is the behaviour before file
// transfer existed.
type InboundFile func(c *Conn, push bool)

// ListenAndAccept starts a TCP server on the given port and sends accepted
// control connections (after handshake) to the returned channel. This allows
// Windows MWB to connect TO us, which is faster after lock/reconnect cycles.
//
// allowedHost restricts inbound connections to the configured peer. Hostnames
// are resolved once at listener startup; resolution failure disables inbound
// connections while leaving the outbound retry path available.
func ListenAndAccept(port int, securityKey, machineName, allowedHost string, stop chan struct{}) (chan *Conn, error) {
	connCh := make(chan *Conn, 1)
	allowedIPs, resolveErr := resolveAllowedPeer(allowedHost)
	if resolveErr != nil {
		slog.Warn("could not resolve configured inbound peer; inbound connections disabled",
			"host", allowedHost, "err", resolveErr)
	}

	addr := fmt.Sprintf(":%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}

	go func() {
		defer func() { _ = ln.Close() }()
		var handshakes sync.WaitGroup
		defer func() {
			handshakes.Wait()
			close(connCh)
		}()
		pending := make(chan struct{}, maxPendingHandshakes)

		slog.Info("listening for incoming MWB connections",
			"port", port, "allowedHost", allowedHost, "allowedIPs", allowedIPs)

		for {
			select {
			case <-stop:
				return
			default:
			}

			// Set accept deadline so we can check stop channel periodically
			if tl, ok := ln.(*net.TCPListener); ok {
				_ = tl.SetDeadline(time.Now().Add(1 * time.Second))
			}

			raw, err := ln.Accept()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				slog.Debug("accept error", "err", err)
				continue
			}

			// Refuse globally routable sources before they can consume handshake
			// work. The shared key remains the authentication control; this is
			// defense in depth.
			if !isAllowedPeer(raw.RemoteAddr(), allowedIPs) {
				slog.Warn("rejected inbound connection from unexpected source",
					"remote", raw.RemoteAddr(), "allowedHost", allowedHost)
				_ = raw.Close()
				continue
			}

			select {
			case pending <- struct{}{}:
			default:
				slog.Warn("rejected inbound connection: too many pending handshakes",
					"remote", raw.RemoteAddr())
				_ = raw.Close()
				continue
			}

			handshakes.Add(1)
			go func(raw net.Conn) {
				defer handshakes.Done()
				defer func() { <-pending }()

				slog.Info("incoming connection", "remote", raw.RemoteAddr())

				conn, err := newSecureStream(raw, securityKey, machineName, false, protocol.MessageChannel, handshakeTimeout)
				if err != nil {
					slog.Error("incoming stream setup failed", "remote", raw.RemoteAddr(), "err", err)
					_ = raw.Close()
					return
				}

				if err := conn.finishControlSetup(machineName); err != nil {
					slog.Error("incoming handshake failed", "remote", raw.RemoteAddr(), "err", err)
					_ = raw.Close()
					return
				}

				slog.Info("incoming connection established", "remote", conn.RemoteName)
				select {
				case connCh <- conn:
				case <-stop:
					_ = conn.Close()
				}
			}(raw)
		}
	}()

	return connCh, nil
}

// doHandshake identifies both machines. The stream already authenticated the
// peer, so each side sends one Handshake naming itself and there is no ack:
// PowerToys drops a connection that sends a second one.
func (c *Conn) doHandshake(machineName string) error {
	hs := &protocol.Packet{Type: protocol.Handshake, Src: c.MachineID}
	hs.SetMachineName(machineName)
	if err := c.SendPacket(hs); err != nil {
		return fmt.Errorf("send: %w", err)
	}

	peer, err := c.RecvPacket()
	if err != nil {
		return fmt.Errorf("recv: %w", err)
	}
	if peer.Type != protocol.Handshake || peer.Src == 0 || peer.Src == protocol.IDAll || peer.MachineName() == "" {
		return fmt.Errorf("peer did not identify itself (packet type %d)", peer.Type)
	}
	c.RemoteName, c.RemoteID = peer.MachineName(), peer.Src
	slog.Info("handshake complete", "remote", c.RemoteName, "remoteID", c.RemoteID)
	return nil
}

// Reader exposes the decrypted stream. The file-transfer channel reads its
// header and body directly from here rather than as packets.
func (c *Conn) Reader() io.Reader { return c.stream }

// Writer exposes the encrypted stream for the same reason.
func (c *Conn) Writer() io.Writer { return c.stream }

// CloseWrite sends the authenticated end of stream. A file channel needs it:
// the receiver discards anything not followed by it.
func (c *Conn) CloseWrite() error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_ = c.raw.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	return c.stream.CloseWrite()
}

// SendPacket marshals, stamps, and sends a packet with a 500ms write deadline
// matching OG MWB's SendTimeout to prevent stuck writes from blocking.
// sendMu serializes all writes: the record counter advances
// on every call and is not safe for concurrent use.
func (c *Conn) SendPacket(p *protocol.Packet) error {
	// Wrap before reaching 0x7FFFFFFF — protocol requires non-zero, non-negative IDs.
	if c.nextID.Load() >= 0x7FFFFF00 {
		c.nextID.Store(0)
	}
	p.ID = c.nextID.Add(1)
	buf := p.Marshal()
	protocol.StampPacket(buf, c.magic)
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_ = c.raw.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_, err := c.stream.Write(buf)
	return err
}

// SendPackets writes several packets back-to-back under a single hold of the
// send lock, so no other goroutine's packet can interleave between them on the
// wire. Clipboard text/image is a multi-packet sequence (chunks + end marker)
// that the Windows receiver reads as one contiguous run; an injected input or
// heartbeat packet mid-sequence — or worse, a second clipboard message's
// chunks — makes the receiver's concatenating deflate decoder splice the two,
// corrupting the result. Keep such sequences atomic on the wire.
func (c *Conn) SendPackets(pkts []*protocol.Packet) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	for _, p := range pkts {
		if c.nextID.Load() >= 0x7FFFFF00 {
			c.nextID.Store(0)
		}
		p.ID = c.nextID.Add(1)
		buf := p.Marshal()
		protocol.StampPacket(buf, c.magic)
		_ = c.raw.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := c.stream.Write(buf); err != nil {
			return err
		}
	}
	return nil
}

// sendChannelHeader writes the raw DATA structure used by Clipboard.ShakeHand.
// Unlike control packets, this header does not carry the MWB magic/checksum
// stamp in bytes 1-3. Stamping it changes the uint32 PackageType from
// Clipboard/ClipboardPush into an unknown value and PowerToys rejects the
// channel before reading any file bytes.
func (c *Conn) sendChannelHeader(p *protocol.Packet) error {
	buf := p.Marshal()
	if len(buf) != protocol.PacketSizeEx {
		return fmt.Errorf("file channel header has %d bytes, want %d", len(buf), protocol.PacketSizeEx)
	}

	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_ = c.raw.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	n, err := c.stream.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

// recvChannelHeader reads the peer's half of the file channel handshake.
//
// ShakeHand writes that packet straight out of the DATA struct rather than
// through the control send path, so it carries no magic stamp and RecvPacket
// rejects it as a magic mismatch. Only the type, name and Src are meaningful
// here, and the channel is already authenticated by the shared key: an
// unstamped header cannot be read at all without it. Requiring the three bytes
// to be zero is also a regression guard against accidentally using SendPacket,
// which was the cause of outbound transfers being silently rejected.
func (c *Conn) recvChannelHeader() (*protocol.Packet, error) {
	buf := make([]byte, protocol.PacketSizeEx)
	if _, err := io.ReadFull(c.stream, buf); err != nil {
		return nil, fmt.Errorf("read channel header: %w", err)
	}
	if buf[1] != 0 || buf[2] != 0 || buf[3] != 0 {
		return nil, fmt.Errorf("file channel header is stamped: type word 0x%08x", binary.LittleEndian.Uint32(buf[:4]))
	}
	return protocol.UnmarshalPacket(buf)
}

// awaitEnd consumes the peer's end of stream.
func (c *Conn) awaitEnd() error {
	var one [1]byte
	n, err := c.stream.Read(one[:])
	if n == 0 && err == io.EOF {
		return nil
	}
	return fmt.Errorf("expected end of stream after the header, got %d bytes: %v", n, err)
}

// RecvPacket reads, validates, and unmarshals a packet.
// silentFor reports how long since the last packet was read from the peer.
// Returns 0 before the first read is recorded so a fresh Conn is never judged
// dead. Drives the heartbeat liveness check.
func (c *Conn) silentFor(now time.Time) time.Duration {
	last := c.lastRecv.Load()
	if last == 0 {
		return 0
	}
	return now.Sub(time.Unix(0, last))
}

func (c *Conn) RecvPacket() (*protocol.Packet, error) {
	buf := make([]byte, protocol.PacketSize)
	if _, err := io.ReadFull(c.stream, buf); err != nil {
		return nil, fmt.Errorf("read packet: %w", err)
	}
	// Any bytes from the peer prove the link is alive — feeds the heartbeat
	// liveness check so a half-open zombie (peer stops reading/responding, e.g.
	// after a lock) gets torn down instead of blocking sends forever.
	c.lastRecv.Store(time.Now().UnixNano())

	if err := protocol.ValidatePacket(buf, c.magic); err != nil {
		return nil, err
	}
	protocol.ClearStamp(buf)

	pt := protocol.PackageType(buf[0])
	if protocol.IsBigPacket(pt) {
		ext := make([]byte, protocol.PacketSize)
		if _, err := io.ReadFull(c.stream, ext); err != nil {
			return nil, fmt.Errorf("read extended: %w", err)
		}
		full := make([]byte, protocol.PacketSizeEx)
		copy(full, buf)
		copy(full[protocol.PacketSize:], ext)
		pkt, err := protocol.UnmarshalPacket(full)
		if err == nil {
			pkt.Raw = full
		}
		return pkt, err
	}

	pkt, err := protocol.UnmarshalPacket(buf)
	if err == nil {
		pkt.Raw = buf
	}
	return pkt, err
}

// Close sends a ByeBye packet (like OG MWB) then closes the connection.
func (c *Conn) Close() error {
	bye := &protocol.Packet{
		Type: protocol.ByeBye,
		Src:  c.MachineID,
		Des:  protocol.IDAll,
	}
	_ = c.SendPacket(bye) // best-effort, don't block on failure
	return c.raw.Close()
}

// DialFile opens a file-transfer connection to the peer.
//
// addr must be the peer's *clipboard* port, which is the base port, not the
// control port. MWB runs skClipboardServer on TcpPort and skMessageServer on
// TcpPort+1; only the former routes a connection into ShakeHand and the file
// receiver. The control port answers with a Handshake instead and the transfer
// is written into a socket that never reads it.
//
// The IV exchange is the same as the control channel's, and the connection is
// then identified by its first packet, where the control channel sends
// Handshake.
//
// That packet also declares which way the bytes flow. MWB's accept side reads
// it as `clientPushData = package.Type == PackageType.ClipboardPush`, so
// ClipboardPush means the dialer sends and the peer reads, while Clipboard
// means the dialer is *asking* for the peer's clipboard and the peer sends —
// which is the pull that MWB's own GetRemoteClipboard performs. Announcing
// Clipboard while pushing leaves both ends waiting to read, and it fails
// silently: the sender still writes its file into the socket and logs success.
//
// The returned Conn is positioned for the caller to write the file header and
// body; the caller owns closing it.
func DialFile(addr, securityKey, machineName string, machineID uint32, timeout time.Duration) (*Conn, error) {
	return dialFileChannel(addr, securityKey, machineName, machineID, timeout, protocol.ClipboardPush)
}

// dialFileChannel opens a clipboard channel announcing kind: ClipboardPush when
// we will send, Clipboard when we are pulling the peer's clipboard.
func dialFileChannel(addr, securityKey, machineName string, machineID uint32, timeout time.Duration, kind protocol.PackageType) (*Conn, error) {
	raw, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("dial file channel: %w", err)
	}

	c, err := newSecureStream(raw, securityKey, machineName, true, protocol.ClipboardChannel, timeout)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}

	hdr := &protocol.Packet{
		Type: kind,
		Src:  machineID,
		// "Other" stages the received file in MWB's private directory and places
		// it on the Windows clipboard. The user can then paste it into any File
		// Explorer folder, which is the normal MWB copy/paste workflow.
		PostAction: protocol.PostActionOther,
	}
	if kind == protocol.Clipboard {
		hdr.Des = protocol.IDAll // as MWB's own GetRemoteClipboard does
	}
	hdr.SetMachineName(machineName)
	if err := c.sendChannelHeader(hdr); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("send file channel header: %w", err)
	}

	// MWB's ShakeHand writes its own header before it reads ours, so a reply is
	// already in flight. Reading it is the step the client is documented to
	// perform, and it is the only evidence this side can obtain that the peer
	// reached its clipboard accept path: everything after this point is a
	// one-way write that succeeds whether or not anyone is reading.
	//
	reply, err := c.recvChannelHeader()
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("receive file channel header: %w", err)
	}
	if reply.Type != protocol.Clipboard && reply.Type != protocol.ClipboardPush {
		_ = raw.Close()
		return nil, fmt.Errorf("receive file channel header: unexpected type %d", reply.Type)
	}
	// The side with no payload ends its stream after identifying itself, and the
	// sender waits to see that end before writing.
	if kind == protocol.Clipboard {
		err = c.CloseWrite()
	} else {
		err = c.awaitEnd()
	}
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("finish file channel header: %w", err)
	}
	c.RemoteName = reply.MachineName()
	c.RemoteID = reply.Src
	slog.Info("file channel accepted", "remote", c.RemoteName, "remoteID", c.RemoteID)

	// The transfer itself is unbounded in time relative to a handshake.
	if err := raw.SetDeadline(time.Time{}); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("clear file channel deadline: %w", err)
	}
	return c, nil
}
