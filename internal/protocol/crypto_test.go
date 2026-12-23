// internal/protocol/crypto_test.go
package protocol

import "testing"

func TestGet24BitHash(t *testing.T) {
	h1 := Get24BitHash("TestSecurityKey!!")
	h2 := Get24BitHash("TestSecurityKey!!")
	if h1 != h2 {
		t.Errorf("same input should produce same hash: %d != %d", h1, h2)
	}
	h3 := Get24BitHash("DifferentKey12345")
	if h1 == h3 {
		t.Error("different input produced same hash (unlikely collision)")
	}
	if Get24BitHash("") != 0 {
		t.Error("empty string should return 0")
	}
}

func TestChecksumAndMagic(t *testing.T) {
	magic := Get24BitHash("TestSecurityKey!!")

	p := &Packet{Type: Mouse, ID: 1, Src: 1, Des: 2}
	p.Mouse.X = 100
	p.Mouse.Y = 200
	buf := p.Marshal()

	StampPacket(buf, magic)

	expectedHi := byte((magic >> 24) & 0xFF)
	expectedLo := byte((magic >> 16) & 0xFF)
	if buf[3] != expectedHi || buf[2] != expectedLo {
		t.Errorf("magic bytes = [%x, %x], want [%x, %x]", buf[2], buf[3], expectedLo, expectedHi)
	}

	if err := ValidatePacket(buf, magic); err != nil {
		t.Errorf("validation failed: %v", err)
	}

	buf[15] ^= 0xFF
	if err := ValidatePacket(buf, magic); err == nil {
		t.Error("validation should fail after corruption")
	}
}
