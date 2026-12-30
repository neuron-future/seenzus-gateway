package daemon

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const renewBefore = 30 * 24 * time.Hour

var errLANIdentity = errors.New("LAN certificate unavailable")

// One atomic record, never serialized to clients. Only the leaf key stays
// resident between renewals. The signing key is loaded again when needed.
type lanRecord struct {
	CA, CAKey, Leaf, LeafKey []byte
}

func issueLAN(now time.Time, ip net.IP, ca *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		NotBefore:             now.Add(-5 * time.Minute),
		BasicConstraintsValid: true,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ca == nil {
		template.Subject = pkix.Name{CommonName: "seenzus-gateway LAN CA " + rand.Text()[:12]}
		template.NotAfter = now.AddDate(10, 0, 0)
		template.IsCA, template.MaxPathLenZero = true, true
		template.KeyUsage = x509.KeyUsageCertSign
		ca, signer = template, key
	} else {
		template.Subject = pkix.Name{CommonName: "seenzus-gateway LAN"}
		template.NotAfter = now.Add(90 * 24 * time.Hour)
		if template.NotAfter.After(ca.NotAfter) {
			template.NotAfter = ca.NotAfter
		}
		template.KeyUsage = x509.KeyUsageDigitalSignature
		template.IPAddresses = []net.IP{ip, net.IPv4(127, 0, 0, 1), net.IPv6loopback}
		template.DNSNames = []string{"localhost"}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, signer)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func readLANPair(der, secret []byte) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, errLANIdentity
	}
	key, err := x509.ParseECPrivateKey(secret)
	if err != nil || key.Curve != elliptic.P256() || !key.PublicKey.Equal(cert.PublicKey) {
		return nil, nil, errLANIdentity
	}
	return cert, key, nil
}

func needsRenewal(leaf, ca *x509.Certificate, now time.Time) bool {
	return leaf.NotAfter.Before(ca.NotAfter) && !now.Add(renewBefore).Before(leaf.NotAfter)
}

// A single daemon owns the data root. The mutex serializes handshakes,
// publication and status reads, including during a live renewal.
type localIdentity struct {
	root, listen string
	readOnly     bool
	mu           sync.Mutex
	ca           *x509.Certificate
	pair         *tls.Certificate
	retry        time.Time
}

func (id *localIdentity) load(now time.Time) error {
	addr, err := config.LANListen(id.listen)
	if err != nil || !addr.Addr().Is4() {
		return errLANIdentity
	}
	ip := net.IP(addr.Addr().AsSlice())
	var rec lanRecord
	exists, err := config.ReadLANIdentity(id.root, &rec)
	if err != nil {
		return errLANIdentity
	}
	var ca, leaf *x509.Certificate
	var signer, key *ecdsa.PrivateKey
	if !exists {
		if id.readOnly || id.ca != nil {
			return errLANIdentity
		}
		ca, signer, err = issueLAN(now, nil, nil, nil)
		if err != nil {
			return errLANIdentity
		}
		rec.CA = ca.Raw
		rec.CAKey, err = x509.MarshalECPrivateKey(signer)
		if err != nil {
			return errLANIdentity
		}
	} else {
		ca, signer, err = readLANPair(rec.CA, rec.CAKey)
		if err != nil || !ca.IsCA || !ca.MaxPathLenZero || ca.CheckSignatureFrom(ca) != nil ||
			now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) || id.ca != nil && !id.ca.Equal(ca) {
			return errLANIdentity
		}
		leaf, key, err = readLANPair(rec.Leaf, rec.LeafKey)
		if err != nil || leaf.IsCA || leaf.CheckSignatureFrom(ca) != nil || now.Before(leaf.NotBefore) ||
			!slices.Equal(leaf.DNSNames, []string{"localhost"}) || len(leaf.IPAddresses) != 3 ||
			!leaf.IPAddresses[1].Equal(net.IPv4(127, 0, 0, 1)) || !leaf.IPAddresses[2].Equal(net.IPv6loopback) {
			return errLANIdentity
		}
	}
	replace := !exists || !leaf.IPAddresses[0].Equal(ip) || !now.Before(leaf.NotAfter)
	if replace && id.readOnly {
		return errLANIdentity
	}
	write := replace || !id.readOnly && needsRenewal(leaf, ca, now)
	if write {
		leaf, key, err = issueLAN(now, ip, ca, signer)
		if err != nil {
			return errLANIdentity
		}
		rec.Leaf = leaf.Raw
		rec.LeafKey, err = x509.MarshalECPrivateKey(key)
		if err != nil {
			return errLANIdentity
		}
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, DNSName: ip.String()}); err != nil {
		return errLANIdentity
	}
	if write {
		err = config.WriteLANIdentity(id.root, !exists, rec)
		if errors.Is(err, config.ErrLANIdentityBusy) {
			return config.ErrLANIdentityBusy
		}
		if err != nil {
			return errLANIdentity
		}
	}
	id.ca = ca
	id.pair = &tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key, Leaf: leaf}
	return nil
}

func (id *localIdentity) certificate(now time.Time) (*tls.Certificate, error) {
	id.mu.Lock()
	defer id.mu.Unlock()
	if !id.readOnly && needsRenewal(id.pair.Leaf, id.ca, now) && !now.Before(id.retry) {
		// Don't turn repeated handshakes into repeated disk writes on failure.
		switch id.load(now) {
		case nil:
			id.retry = time.Time{}
		case config.ErrLANIdentityBusy:
			id.retry = now.Add(time.Second)
		default:
			id.retry = now.Add(time.Hour)
		}
	}
	if !id.validAt(now) {
		return nil, errLANIdentity
	}
	return id.pair, nil
}

// Call with mu held. Observing status must not trigger issuance.
func (id *localIdentity) validAt(now time.Time) bool {
	return !now.Before(id.pair.Leaf.NotBefore) && now.Before(id.pair.Leaf.NotAfter) &&
		!now.Before(id.ca.NotBefore) && now.Before(id.ca.NotAfter)
}

func (id *localIdentity) serverIdentity() (string, *tls.Config, error) {
	if err := id.load(time.Now()); err != nil {
		return "", nil, err
	}
	return lanURL(id.listen), &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return id.certificate(time.Now()) },
	}, nil
}

type lanTrust struct {
	CA, Leaf string
	DER      []byte
	Valid    bool
	Renewal  string
}

func (id *localIdentity) trust() lanTrust {
	id.mu.Lock()
	defer id.mu.Unlock()
	now := time.Now()
	trust := lanTrust{
		CA:    fmt.Sprintf("%X", sha256.Sum256(id.ca.Raw)),
		Leaf:  fmt.Sprintf("%X", sha256.Sum256(id.pair.Leaf.Raw)),
		DER:   bytes.Clone(id.ca.Raw),
		Valid: id.validAt(now),
	}
	if needsRenewal(id.pair.Leaf, id.ca, now) {
		if id.readOnly {
			trust.Renewal = "read_only"
		} else if !id.retry.IsZero() {
			trust.Renewal = "failed"
		}
	}
	return trust
}
