// internal/protocol/stream.go
package protocol

// The PowerToys 0.103 wire format (AuthenticatedStream.cs, PowerToys PR #52944):
// a cleartext hello each way, then AES-256-GCM records in both directions.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"golang.org/x/crypto/pbkdf2"
)

// Channel is the purpose of a connection; both ends must name the same one.
type Channel byte

const (
	MessageChannel   Channel = 0
	ClipboardChannel Channel = 1
)

const (
	helloMagic       = "MWB\x01"
	challengeSize    = 32
	helloSize        = len(helloMagic) + 2 + challengeSize // magic, channel, is-client, random
	keyIterations    = 100000
	keySize          = 32
	recordHeaderSize = 2
	// MaxRecordPayload is the largest plaintext PowerToys accepts in one record.
	MaxRecordPayload = 16 * 1024
)

// Stream is one authenticated connection. Reads and writes are independent, but
// neither is safe for concurrent use with itself.
type Stream struct {
	rw               io.ReadWriter
	send, recv       cipher.AEAD
	sendSeq, recvSeq uint32
	pending          []byte // decrypted bytes not yet returned by Read
	readErr          error  // sticky: a bad or final record ends the stream
	writeErr         error  // sticky: after a partial record nothing can follow
}

// OpenStream exchanges hellos, derives the two directional keys and confirms
// that the peer holds the same security key.
func OpenStream(rw io.ReadWriter, securityKey string, isClient bool, channel Channel) (*Stream, error) {
	local := make([]byte, helloSize)
	copy(local, helloMagic)
	local[len(helloMagic)] = byte(channel)
	if isClient {
		local[len(helloMagic)+1] = 1
	}
	if _, err := rand.Read(local[helloSize-challengeSize:]); err != nil {
		return nil, fmt.Errorf("generate hello: %w", err)
	}
	if _, err := rw.Write(local); err != nil {
		return nil, fmt.Errorf("send hello: %w", err)
	}

	remote := make([]byte, helloSize)
	if _, err := io.ReadFull(rw, remote); err != nil {
		return nil, fmt.Errorf("read hello: %w", err)
	}
	if !bytes.HasPrefix(remote, []byte(helloMagic)) {
		return nil, errors.New("unsupported protocol version: the peer needs PowerToys 0.103 or newer")
	}
	if remote[len(helloMagic)] != byte(channel) || remote[len(helloMagic)+1] != 1-local[len(helloMagic)+1] {
		return nil, errors.New("connection channel or role does not match")
	}

	// The salt is both hellos, client first.
	client, server := local, remote
	if !isClient {
		client, server = remote, local
	}
	keys := pbkdf2.Key([]byte(securityKey), append(bytes.Clone(client), server...), keyIterations, 2*keySize, sha512.New)
	sendKey, recvKey := keys[:keySize], keys[keySize:]
	if !isClient {
		sendKey, recvKey = recvKey, sendKey
	}

	s := &Stream{rw: rw}
	var err error
	if s.send, err = newGCM(sendKey); err != nil {
		return nil, err
	}
	if s.recv, err = newGCM(recvKey); err != nil {
		return nil, err
	}

	// Record zero is empty in both directions and proves possession of the key.
	if err := s.writeRecord(nil); err != nil {
		return nil, fmt.Errorf("send confirmation: %w", err)
	}
	first, err := s.readRecord()
	if err != nil {
		return nil, fmt.Errorf("read confirmation: %w", err)
	}
	if len(first) != 0 {
		return nil, errors.New("expected an empty confirmation record")
	}
	return s, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes.NewCipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// nextNonce returns the 12-byte nonce for seq and advances it. A nonce must
// never repeat under one key, so the counter is not allowed to wrap.
func nextNonce(seq *uint32) ([]byte, error) {
	if *seq == math.MaxUint32 {
		return nil, errors.New("connection reached its record limit")
	}
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint32(nonce[8:], *seq)
	*seq++
	return nonce, nil
}

func (s *Stream) writeRecord(p []byte) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	nonce, err := nextNonce(&s.sendSeq)
	if err == nil {
		record := binary.BigEndian.AppendUint16(make([]byte, 0, recordHeaderSize+len(p)+s.send.Overhead()), uint16(len(p)))
		record = s.send.Seal(record, nonce, p, record[:recordHeaderSize])
		_, err = s.rw.Write(record)
	}
	s.writeErr = err
	return err
}

// readRecord returns the next record's plaintext. A connection that closes
// between records is truncation, not an end of stream, so it never yields EOF.
func (s *Stream) readRecord() ([]byte, error) {
	header := make([]byte, recordHeaderSize)
	if _, err := io.ReadFull(s.rw, header); err != nil {
		return nil, noEOF(err)
	}
	length := int(binary.BigEndian.Uint16(header))
	if length > MaxRecordPayload {
		return nil, fmt.Errorf("record length %d exceeds %d", length, MaxRecordPayload)
	}
	body := make([]byte, length+s.recv.Overhead())
	if _, err := io.ReadFull(s.rw, body); err != nil {
		return nil, noEOF(err)
	}
	nonce, err := nextNonce(&s.recvSeq)
	if err != nil {
		return nil, err
	}
	plain, err := s.recv.Open(body[:0], nonce, body, header)
	if err != nil {
		return nil, fmt.Errorf("record failed verification (do the security keys match?): %w", err)
	}
	return plain, nil
}

func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Write encrypts p as one or more records.
func (s *Stream) Write(p []byte) (int, error) {
	var written int
	for written < len(p) {
		n := min(len(p)-written, MaxRecordPayload)
		if err := s.writeRecord(p[written : written+n]); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// CloseWrite sends the authenticated end marker. Nothing can be written after.
func (s *Stream) CloseWrite() error {
	if err := s.writeRecord(nil); err != nil {
		return err
	}
	s.writeErr = errors.New("write after end of stream")
	return nil
}

// Read returns io.EOF only once the peer's end marker has been verified.
func (s *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.pending) == 0 {
		if s.readErr != nil {
			return 0, s.readErr
		}
		plain, err := s.readRecord()
		if err == nil && len(plain) == 0 {
			err = io.EOF
		}
		if err != nil {
			s.readErr = err
			return 0, err
		}
		s.pending = plain
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}
