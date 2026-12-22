// Package updater stages signed releases and guards local binary replacement.
package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Release builds inject the signer public key with -ldflags -X. Source
// builds have no trust root. Never bootstrap trust from update metadata.
var publicKeyHex = ""

func verificationKey(pin string) ed25519.PublicKey {
	if !hashPattern.MatchString(pin) {
		return nil
	}
	key, err := hex.DecodeString(pin)
	if err != nil || bytes.Equal(key, make([]byte, ed25519.PublicKeySize)) {
		return nil
	}
	return key
}

func (m *Manager) configured() bool { return len(m.key) == ed25519.PublicKeySize }

func missingKey() error {
	return config.NewError(4, "update_signing_key_unconfigured", "No OTA verification public key configured in this build.")
}

const maxArtifact = 128 << 20
const maxManifest = 64 << 10

var target = runtime.GOOS + "-" + runtime.GOARCH
var hashPattern = regexp.MustCompile("^[a-f0-9]{64}$")
var unsafe = errors.New("invalid update data")

type artifact struct {
	URL  string `json:"url"`
	Size int64  `json:"size"`
	SHA  string `json:"sha256"`
}
type manifest struct {
	Version       string              `json:"version"`
	Channel       string              `json:"channel"`
	NotesURL      string              `json:"notes_url"`
	NotesSummary  string              `json:"notes_summary"`
	EngineVersion string              `json:"engine_version,omitempty"`
	EngineImage   string              `json:"engine_image"`
	Targets       map[string]artifact `json:"targets"`
}
type proof struct {
	Raw       []byte
	Signature []byte
}

func newer(a, b string) bool {
	if !config.ReleaseVersion(a) || !config.ReleaseVersion(b) {
		return false
	}
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i, s := range x {
		if len(s) != len(y[i]) {
			return len(s) > len(y[i])
		}
		if s != y[i] {
			return s > y[i]
		}
	}
	return false
}
func safeNotes(s string) string {
	const releases = "https://github.com/neuron-future/seenzus-gateway-releases/releases"
	if s == releases {
		return s
	}
	if suffix, ok := strings.CutPrefix(s, releases+"/tag/v"); ok && config.ReleaseVersion(suffix) {
		return s
	}
	return ""
}
func (m *Manager) verify(p proof, channel string) (manifest, error) {
	var doc manifest
	if len(p.Raw) > maxManifest || len(m.key) != ed25519.PublicKeySize || !ed25519.Verify(m.key, p.Raw, p.Signature) {
		return doc, unsafe
	}
	dec := json.NewDecoder(bytes.NewReader(p.Raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&doc) != nil || dec.Decode(new(any)) != io.EOF || !config.ReleaseVersion(doc.Version) || doc.Channel != channel || len(doc.NotesSummary) > 512 || strings.IndexFunc(doc.NotesSummary, unicode.IsControl) >= 0 || doc.EngineImage != "" && !config.ValidEngineImage(doc.EngineImage) {
		return manifest{}, unsafe
	}
	if doc.EngineVersion != "" && (!config.ReleaseVersion(doc.EngineVersion) || !strings.HasPrefix(doc.EngineImage, config.EngineRepository+"@sha256:")) {
		return manifest{}, unsafe
	}
	doc.NotesURL = safeNotes(doc.NotesURL)
	a, ok := doc.Targets[target]
	if !ok || a.Size < 1 || a.Size > maxArtifact || !hashPattern.MatchString(a.SHA) || !config.HTTPSResource(a.URL) {
		return manifest{}, unsafe
	}
	return doc, nil
}
func sum(data []byte) string { v := sha256.Sum256(data); return hex.EncodeToString(v[:]) }

// Resolve and dial a checked numeric address in one operation. No ambient
// proxy, redirects, credentials or cookies participate in the trust boundary.
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.Zone() != "" {
		return false
	}
	// Allow 198.18.0.0/15 because transparent TUN proxies (Clash/Mihomo/Surge)
	// map public domains to Fake-IP addresses in that range; TLS + Ed25519 still apply.
	for _, prefix := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2001:db8::/32", "2002::/16", "fec0::/10"} {
		if netip.MustParsePrefix(prefix).Contains(ip) {
			return false
		}
	}
	return true
}
func publicDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, unsafe
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, unsafe
	}
	for _, ip := range ips {
		if !publicAddress(ip) {
			return nil, unsafe
		}
	}
	for _, ip := range ips {
		conn, e := (&net.Dialer{Timeout: 7 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if e == nil {
			return conn, nil
		}
	}
	return nil, unsafe
}
func transport() *http.Transport {
	return &http.Transport{DialContext: publicDial, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second, MaxResponseHeaderBytes: 16 << 10, DisableCompression: true, IdleConnTimeout: 15 * time.Second}
}
func (m *Manager) get(ctx context.Context, url string, limit int64, w io.Writer) (int64, error) {
	if !config.HTTPSResource(url) {
		return 0, unsafe
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return 0, unsafe
	}
	c := http.Client{Transport: m.transport, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, e := c.Do(req)
	if e != nil {
		return 0, unsafe
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength > limit || res.Header.Get("Content-Encoding") != "" {
		return 0, unsafe
	}
	n, e := io.Copy(w, io.LimitReader(res.Body, limit+1))
	if e != nil || n > limit {
		return 0, unsafe
	}
	return n, nil
}
func (m *Manager) fetch(ctx context.Context, c config.UpdateSettings) (proof, error) {
	url := c.ManifestEndpoint()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var raw, sig bytes.Buffer
	if _, e := m.get(ctx, url, maxManifest, &raw); e != nil {
		return proof{}, e
	}
	if _, e := m.get(ctx, url+".sig", ed25519.SignatureSize, &sig); e != nil {
		return proof{}, e
	}
	return proof{raw.Bytes(), sig.Bytes()}, nil
}
