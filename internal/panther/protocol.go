// Package panther implements the X2 factory-label provisioning protocol.
package panther

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	serviceUUID = "369c0d90-f1b5-46cc-8cf9-09515fa9a230"
	challenge   = "369c0d91-f1b5-46cc-8cf9-09515fa9a230"
	config      = "369c0d92-f1b5-46cc-8cf9-09515fa9a230"
	status      = "369c0d93-f1b5-46cc-8cf9-09515fa9a230"
	scan        = "369c0d94-f1b5-46cc-8cf9-09515fa9a230"
)

var (
	serialRE  = regexp.MustCompile(`^[\w-]{1,40}$`)
	keyRE     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	sessionRE = regexp.MustCompile(`^wps_[\w-]{24}$`)
	errDenied = errors.New("setup unavailable")
)

type label struct {
	Serial      string `json:"sn"`
	Key         string `json:"pair_key"`
	Environment string `json:"environment"`
}

func (l label) valid() bool {
	return serialRE.MatchString(l.Serial) && keyRE.MatchString(l.Key) && (l.Environment == "cn" || l.Environment == "global")
}

// This fixed domain separator is shared with existing factory labels and
// mobile clients. A product rename must not change the derived keys.
const setupDomain = "\x6d\x6f\x74\x65-v1:"

func (l label) derive(purpose string) []byte {
	sum := sha256.Sum256([]byte(setupDomain + purpose + ":" + l.Serial + ":" + l.Key))
	return sum[:]
}

func (l label) aead(purpose string) cipher.AEAD {
	block, _ := aes.NewCipher(l.derive(purpose))
	gcm, _ := cipher.NewGCM(block)
	return gcm
}

type credentials struct {
	SSID     string `json:"ssid"`
	Password string `json:"password"`
}

func validName(s string) bool {
	return len(s) > 0 && len(s) <= 32 && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool { return r < 32 }) < 0
}

func (l label) decrypt(packet, nonce []byte) (credentials, error) {
	aead := l.aead("wifi")
	if len(packet) < aead.NonceSize()+aead.Overhead() {
		return credentials{}, errDenied
	}
	plain, err := aead.Open(nil, packet[:12], packet[12:], nonce)
	defer clear(plain)
	var c credentials
	if err != nil || !utf8.Valid(plain) || json.Unmarshal(plain, &c) != nil || !validName(c.SSID) || len(c.Password) > 63 || len(utf16.Encode([]rune(c.Password))) < 8 || strings.IndexFunc(c.Password, func(r rune) bool { return r < 32 }) >= 0 {
		return credentials{}, errDenied
	}
	return c, nil
}

// Provision holds an exclusive reservation on the unbound connector, calls
// connect, then creates the claim-bound Device Flow. It returns only a session ID.
type Provision func(ctx context.Context, environment, claimHash string, connect func() error) (string, error)

type wireless interface {
	connect(context.Context, credentials) error
	networks(context.Context) ([]string, error)
}

type peer struct {
	expires                 time.Time
	reply, packet, networks []byte
	seq                     int
	status                  string
}

type window struct {
	ctx       context.Context
	label     label
	wifi      wireless
	provision Provision
	mu        sync.Mutex
	peers     map[string]*peer
	busy      bool
	ready     bool
	lastScan  time.Time
	jobs      sync.WaitGroup
}

func (w *window) write(device, id string, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil || device == "" || w.busy || w.ready {
		return errDenied
	}
	now := time.Now()
	for d, p := range w.peers {
		if !now.Before(p.expires) {
			delete(w.peers, d)
		}
	}
	if id == challenge {
		if len(data) != 16 || len(w.peers) >= 16 && w.peers[device] == nil {
			return errDenied
		}
		nonce := make([]byte, 16)
		rand.Read(nonce)
		mac := hmac.New(sha256.New, w.label.derive("proof"))
		mac.Write(data)
		mac.Write(nonce)
		w.peers[device] = &peer{reply: mac.Sum(nonce), expires: now.Add(time.Minute)}
		return nil
	}
	p := w.peers[device]
	if p == nil || p.status != "" {
		return errDenied
	}
	if id == scan {
		// Optional extension. A truncated MAC fits the minimum BLE MTU.
		mac := hmac.New(sha256.New, w.label.derive("scan-request"))
		mac.Write(p.reply[:16])
		if !hmac.Equal(data, mac.Sum(nil)[:16]) || p.networks != nil || now.Sub(w.lastScan) < 10*time.Second {
			return errDenied
		}
		w.lastScan = now
		p.networks = []byte("scanning")
		w.jobs.Add(1)
		go func() {
			defer w.jobs.Done()
			ctx, cancel := context.WithTimeout(w.ctx, 8*time.Second)
			defer cancel()
			names, err := w.wifi.networks(ctx)
			result := []byte("failed")
			if err == nil {
				// Attribute values are limited to 512 bytes, including IV and tag.
				for len(names) > 0 {
					b, _ := json.Marshal(names)
					if len(b) <= 484 {
						break
					}
					names = names[:len(names)-1]
				}
				b, _ := json.Marshal(append([]string{}, names...))
				iv := make([]byte, 12)
				rand.Read(iv)
				result = w.label.aead("scan").Seal(iv, iv, b, p.reply[:16])
			}
			w.mu.Lock()
			p.networks = result
			w.mu.Unlock()
		}()
		return nil
	}
	if id != config || len(data) < 3 || len(data) > 20 || int(data[0]) != p.seq || data[1] > 1 || data[1] == 0 && len(data) != 20 || len(p.packet)+len(data)-2 > 256 {
		delete(w.peers, device)
		return errDenied
	}
	p.packet = append(p.packet, data[2:]...)
	p.seq++
	if data[1] == 0 {
		return nil
	}
	c, err := w.label.decrypt(p.packet, p.reply[:16])
	p.packet = nil
	if err != nil {
		delete(w.peers, device)
		return errDenied
	}
	p.status = "connecting"
	p.expires = now.Add(65 * time.Second)
	w.busy = true
	w.jobs.Add(1)
	go func() {
		defer w.jobs.Done()
		ctx, cancel := context.WithTimeout(w.ctx, 55*time.Second)
		defer cancel()
		id, e := w.provision(ctx, w.label.Environment, hex.EncodeToString(w.label.derive("claim")), func() error { return w.wifi.connect(ctx, c) })
		w.mu.Lock()
		defer w.mu.Unlock()
		w.busy = false
		p.status = "failed"
		if e == nil && sessionRE.MatchString(id) && w.ctx.Err() == nil {
			p.status = id
			w.ready = true
		}
	}()
	return nil
}

func (w *window) read(device, id string, offset uint16) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.peers[device]
	if w.ctx.Err() != nil || p == nil || !time.Now().Before(p.expires) {
		return nil, errDenied
	}
	var b []byte
	switch id {
	case challenge:
		b = p.reply
	case status:
		b = []byte(p.status)
	case scan:
		b = p.networks
	}
	if len(b) == 0 || int(offset) > len(b) {
		return nil, errDenied
	}
	return b[offset:], nil
}

// Drain only after cancellation. Holding mu here ensures no dispatcher can
// race an Add with Wait, even when BlueZ already queued a final write.
func (w *window) drain() {
	w.mu.Lock()
	w.mu.Unlock()
	w.jobs.Wait()
}
