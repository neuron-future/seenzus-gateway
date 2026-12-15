package panther

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestFactoryProtocolCompatibility(t *testing.T) {
	for _, p := range []dbus.ObjectPath{app, service, advertisement} {
		if !p.IsValid() {
			t.Fatalf("invalid BlueZ object path %q", p)
		}
	}
	// Independent v1 test vector for a synthetic factory label.
	l := label{"X2-1", strings.Repeat("b", 64), "cn"}
	if hex.EncodeToString(l.derive("claim")) != "f3e9c3c7bb09f8b1850006907fa4a599b702adce4b4b187f6814ec88fb8f0c02" {
		t.Fatal("factory claim derivation changed")
	}
}

type mockRadio struct{ calls atomic.Int32 }

func (m *mockRadio) connect(ctx context.Context, c credentials) error {
	if c.SSID != "客厅" || c.Password != "pass水123" {
		return errDenied
	}
	m.calls.Add(1)
	return nil
}
func (m *mockRadio) networks(context.Context) ([]string, error) {
	return []string{"ROOM", "客厅"}, nil
}

const id = "wps_abcdefghijklmnopqrstuvwx"
const peerA = "/org/bluez/hci0/dev_AA"
const peerB = "/org/bluez/hci0/dev_BB"

func fixture(t *testing.T) (*window, *mockRadio) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	radio := &mockRadio{}
	w := &window{ctx: ctx, label: label{"X2-1", strings.Repeat("b", 64), "cn"}, wifi: radio, peers: map[string]*peer{}}
	w.provision = func(ctx context.Context, env, claim string, connect func() error) (string, error) {
		digest := sha256.Sum256([]byte("\x6d\x6f\x74\x65-v1:claim:X2-1:" + strings.Repeat("b", 64)))
		if env != "cn" || claim != hex.EncodeToString(digest[:]) {
			t.Error("invalid claim")
			return "", errDenied
		}
		return id, connect()
	}
	t.Cleanup(func() { cancel(); w.drain() })
	return w, radio
}
func challengePacket(t *testing.T, w *window) ([]byte, []byte) {
	t.Helper()
	client := bytes.Repeat([]byte{0x55}, 16)
	if w.write(peerA, challenge, client) != nil {
		t.Fatal("challenge")
	}
	b, err := w.read(peerA, challenge, 0)
	tail, e := w.read(peerA, challenge, 22)
	if err != nil || e != nil || len(b) != 48 || !bytes.Equal(tail, b[22:]) {
		t.Fatal("long read")
	}
	proof := sha256.Sum256([]byte("\x6d\x6f\x74\x65-v1:proof:X2-1:" + strings.Repeat("b", 64)))
	mac := hmac.New(sha256.New, proof[:])
	mac.Write(append(client, b[:16]...))
	if !hmac.Equal(b[16:], mac.Sum(nil)) {
		t.Fatal("invalid proof")
	}
	key := sha256.Sum256([]byte("\x6d\x6f\x74\x65-v1:wifi:X2-1:" + strings.Repeat("b", 64)))
	block, _ := aes.NewCipher(key[:])
	aead, _ := cipher.NewGCM(block)
	iv := bytes.Repeat([]byte{5}, 12)
	packet := aead.Seal(iv, iv, []byte(`{"ssid":"客厅","password":"pass水123"}`), b[:16])
	return packet, b[:16]
}
func send(w *window, p []byte) error {
	for i := 0; i < len(p); i += 18 {
		header := []byte{byte(i / 18), 0}
		if i+18 >= len(p) {
			header[1] = 1
		}
		if err := w.write(peerA, config, append(header, p[i:min(i+18, len(p))]...)); err != nil {
			return err
		}
	}
	return nil
}
func TestAppProtocol(t *testing.T) {
	w, radio := fixture(t)
	packet, nonce := challengePacket(t, w)
	if w.write(peerB, config, []byte{0, 1, 1}) == nil || w.write(peerA, scan, make([]byte, 16)) == nil {
		t.Fatal("unauthenticated peer")
	}
	mac := hmac.New(sha256.New, w.label.derive("scan-request"))
	mac.Write(nonce)
	if w.write(peerA, scan, mac.Sum(nil)[:16]) != nil {
		t.Fatal("authenticated scan denied")
	}
	w.jobs.Wait()
	data, err := w.read(peerA, scan, 0)
	if err != nil || len(data) < 28 || bytes.Contains(data, []byte("ROOM")) {
		t.Fatal("unprotected scan")
	}
	plain, e := w.label.aead("scan").Open(nil, data[:12], data[12:], nonce)
	if e != nil || string(plain) != `["ROOM","客厅"]` {
		t.Fatal("scan response")
	}
	if send(w, packet) != nil {
		t.Fatal("configuration")
	}
	w.jobs.Wait()
	got, err := w.read(peerA, status, 0)
	if err != nil || string(got) != id || radio.calls.Load() != 1 {
		t.Fatal("session")
	}
	if _, e := w.read(peerB, status, 0); e == nil || send(w, packet) == nil || w.write(peerB, challenge, make([]byte, 16)) == nil {
		t.Fatal("leak or replay")
	}
}
func TestInvalidPackets(t *testing.T) {
	w, radio := fixture(t)
	for _, bad := range [][]byte{nil, {1, 1, 1}, {0, 0, 1}, {0, 2, 1}, make([]byte, 21)} {
		challengePacket(t, w)
		if w.write(peerA, config, bad) == nil {
			t.Fatal("accepted invalid chunk")
		}
	}
	packet, _ := challengePacket(t, w)
	challengePacket(t, w)
	if send(w, packet) == nil {
		t.Fatal("stale challenge")
	}
	packet, _ = challengePacket(t, w)
	w.label.Key = strings.Repeat("c", 64)
	if send(w, packet) == nil {
		t.Fatal("wrong factory key")
	}
	w.label.Key = strings.Repeat("b", 64)
	packet, _ = challengePacket(t, w)
	packet[len(packet)-1] ^= 1
	if send(w, packet) == nil {
		t.Fatal("corrupted tag")
	}
	packet, _ = challengePacket(t, w)
	w.peers[peerA].expires = time.Now()
	if send(w, packet) == nil || radio.calls.Load() != 0 {
		t.Fatal("expired")
	}
}
func TestBlueZ(t *testing.T) {
	w, _ := fixture(t)
	if len(attributes()) != 5 || dbus.SignatureOf(attributes()).String() != "a{oa{sa{sv}}}" {
		t.Fatal("object manager")
	}
	a := attribute{w, ":1.2", challenge}
	opts := values{"device": variant(path(peerA))}
	if a.WriteValue(":1.9", make([]byte, 16), opts) == nil || a.WriteValue(":1.2", make([]byte, 16), opts) != nil {
		t.Fatal("sender")
	}
	opts["offset"] = variant(uint16(22))
	if data, err := a.ReadValue(":1.2", opts); err != nil || len(data) != 26 {
		t.Fatal("read blob")
	}
	opts["offset"] = variant(uint16(49))
	if _, err := a.ReadValue(":1.2", opts); err == nil {
		t.Fatal("offset")
	}
	if dbus.SignatureOf(profile(credentials{})).String() != "a{sa{sv}}" {
		t.Fatal("profile signature")
	}
}
func TestCancelInFlight(t *testing.T) {
	w, _ := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.ctx = ctx
	w.provision = func(ctx context.Context, env, digest string, connect func() error) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	packet, _ := challengePacket(t, w)
	if send(w, packet) != nil {
		t.Fatal("config")
	}
	data, e := w.read(peerA, status, 0)
	if e != nil || string(data) != "connecting" {
		t.Fatal("pending")
	}
	cancel()
	w.drain()
	if _, e = w.read(peerA, status, 0); e == nil || w.write(peerA, challenge, make([]byte, 16)) == nil {
		t.Fatal("window not closed")
	}
}
