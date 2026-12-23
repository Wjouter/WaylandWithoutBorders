// internal/protocol/stream_test.go
package protocol

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
)

const testKey = "TestSecurityKey!!"

// open connects a client and a server stream over loopback TCP. net.Pipe would
// deadlock: both ends write their hello before reading.
func open(t *testing.T, clientKey, serverKey string, serverChannel Channel) (client, server *Stream, clientConn net.Conn, clientErr, serverErr error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() //nolint:errcheck

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			serverErr = err
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		if server, serverErr = OpenStream(conn, serverKey, false, serverChannel); serverErr != nil {
			_ = conn.Close()
		}
	}()

	clientConn, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })
	if client, clientErr = OpenStream(clientConn, clientKey, true, MessageChannel); clientErr != nil {
		_ = clientConn.Close()
	}
	<-done
	return
}

func TestStreamRoundTripAndEnd(t *testing.T) {
	client, server, _, cerr, serr := open(t, testKey, testKey, MessageChannel)
	if cerr != nil || serr != nil {
		t.Fatal(cerr, serr)
	}

	// Both directions, the first spanning several records.
	for i, pair := range [][2]*Stream{{client, server}, {server, client}} {
		want := bytes.Repeat([]byte{byte(i + 1)}, 3*MaxRecordPayload+7)
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			_, _ = pair[0].Write(want)
			_ = pair[0].CloseWrite()
		}()
		got, err := io.ReadAll(pair[1])
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("direction %d: %d bytes, err %v", i, len(got), err)
		}
		<-sent
		if _, err := pair[0].Write([]byte("late")); err == nil {
			t.Error("write after CloseWrite succeeded")
		}
	}
}

func TestStreamTruncationIsNotEOF(t *testing.T) {
	client, server, conn, cerr, serr := open(t, testKey, testKey, MessageChannel)
	if cerr != nil || serr != nil {
		t.Fatal(cerr, serr)
	}
	if _, err := client.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close() // no end marker
	if _, err := io.ReadAll(server); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v, want ErrUnexpectedEOF", err)
	}
}

func TestStreamRejectsTampering(t *testing.T) {
	_, server, conn, cerr, serr := open(t, testKey, testKey, MessageChannel)
	if cerr != nil || serr != nil {
		t.Fatal(cerr, serr)
	}
	forged := append([]byte{0, 4}, make([]byte, 4+16)...)
	if _, err := conn.Write(forged); err != nil {
		t.Fatal(err)
	}
	if n, err := server.Read(make([]byte, 16)); err == nil || n != 0 {
		t.Errorf("forged record accepted: n=%d err=%v", n, err)
	}
}

func TestStreamWrongKey(t *testing.T) {
	_, _, _, cerr, serr := open(t, testKey, "WrongSecurityKey!", MessageChannel)
	if cerr == nil || serr == nil {
		t.Errorf("mismatched keys opened a stream: client %v, server %v", cerr, serr)
	}
}

func TestStreamWrongChannel(t *testing.T) {
	_, _, _, cerr, serr := open(t, testKey, testKey, ClipboardChannel)
	if cerr == nil || serr == nil {
		t.Errorf("mismatched channels opened a stream: client %v, server %v", cerr, serr)
	}
}
