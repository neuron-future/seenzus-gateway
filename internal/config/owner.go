package config

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
)

// This host authority lives outside backup.managed. Restoring an older engine
// snapshot must neither import a password nor reopen registration.
const ownerFile = "local-owner.json"
const ownerKDF = "pbkdf2-sha256-600000-v1"
const ownerWindow = 5 * time.Minute

var ownerName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,31}$`)

type ownerRecord struct {
	Username       string `json:",omitempty"`
	Install        string
	Scheme         string
	Salt, Verifier []byte
	Challenge      []byte
	Until          time.Time
	Preinstalled   bool   `json:",omitempty"`
	SeedChecksum   []byte `json:",omitempty"`
}

// Detect damage in transit, including a changed but still well-formed digest.
// The trusted installer and protected directory establish provenance.
func offlineSeed(digest []byte) ownerRecord {
	sum := sha256.Sum256(digest)
	return ownerRecord{Challenge: digest, Preinstalled: true, SeedChecksum: sum[:]}
}

func validOfflineSeed(data []byte) bool {
	var o ownerRecord
	if json.Unmarshal(data, &o) != nil || len(o.Challenge) != sha256.Size {
		return false
	}
	// Only accept the exact, unused record emitted by PrepareOwner.
	expected, err := json.MarshalIndent(offlineSeed(o.Challenge), "", "  ")
	return err == nil && bytes.Equal(data, append(expected, '\n'))
}

func newApproval() (string, []byte) {
	var raw [16]byte
	rand.Read(raw[:])
	code := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:])
	h := sha256.Sum256([]byte(code))
	return code, h[:]
}

// PrepareOwner creates a separate per-device staging directory on the trusted
// installer. No device access or existing gateway credentials are required.
func PrepareOwner(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || os.Mkdir(dir, 0700) != nil {
		return "", NewError(2, "owner_directory", "Specify a new absolute directory under a protected parent.")
	}
	code, digest := newApproval()
	record := offlineSeed(digest)
	if atomicJSON(filepath.Join(dir, ownerFile), record) != nil {
		return "", ownerUnavailable()
	}
	return code, nil
}

// Only Init's fresh-root branch can activate offline provisioning. Persist the
// deadline before publishing config.json so a retry never extends the window.
func provisionOwner(root, installID string) (string, error) {
	path := filepath.Join(root, ownerFile)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	var o ownerRecord
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return "", ownerUnavailable()
	}
	data, err := ReadManagedFile(path)
	if err != nil || json.Unmarshal(data, &o) != nil ||
		(o.Install == "" && !validOfflineSeed(data)) ||
		!o.Preinstalled || o.Until.IsZero() != (o.Install == "") || o.Scheme != "" || o.Username != "" ||
		len(o.Challenge) != sha256.Size || len(o.Salt) != 0 || len(o.Verifier) != 0 {
		return "", ownerUnavailable()
	}
	if installID != "" && o.Until.IsZero() {
		o.SeedChecksum = nil
		o.Install = installID
		o.Until = time.Now().UTC().Add(24 * time.Hour)
		if err := atomicJSON(path, o); err != nil {
			return "", ownerUnavailable()
		}
	}
	return o.Install, nil
}

func readOwner(root string) (ownerRecord, error) {
	var o ownerRecord
	path := filepath.Join(root, ownerFile)
	if fi, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return o, nil
	} else if err != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return o, ownerUnavailable()
	}
	settings, e := Load(root)
	if e != nil || load(path, &o) != nil || o.Install == "" {
		return ownerRecord{}, ownerUnavailable()
	}
	if o.Install == settings.InstallID && o.Scheme == ownerKDF && len(o.Salt) == 16 && len(o.Verifier) == 32 && len(o.Challenge) == 0 && o.Until.IsZero() {
		if o.Username == "" {
			o.Username = "owner" // Records written before configurable usernames.
		} else if !ownerName.MatchString(o.Username) {
			return ownerRecord{}, ownerUnavailable()
		}
		return o, nil
	}
	// A previous version could strand an expired challenge across a restore.
	// Never treat a mismatched verifier or live challenge as an empty record.
	if o.Scheme == "" && o.Username == "" && len(o.Challenge) == 32 && len(o.Salt) == 0 && len(o.Verifier) == 0 && !o.Until.IsZero() &&
		(o.Install == settings.InstallID || !time.Now().Before(o.Until)) {
		return o, nil
	}
	return ownerRecord{}, ownerUnavailable()
}

// WithOwnerLock serializes host approval, enrollment and the complete restore
// transaction, including live file swaps, restart and any rollback.
func WithOwnerLock(root string, fn func() error) error {
	return acquire(root, "owner", fn)
}

// WithCurrentOwner runs under the connector lock. Never wait for restore,
// which takes the owner lock first and may need to close this connector.
func WithCurrentOwner(root string, signedIn bool, fn func() error) error {
	lock := flock.New(filepath.Join(root, ".owner.lock"))
	ok, err := lock.TryLock()
	if err != nil || !ok {
		return ownerUnavailable()
	}
	defer lock.Unlock()
	claimed, pending, err := OwnerState(root)
	if err != nil || pending || claimed != signedIn || restoreInProgress(root) {
		return ownerDenied()
	}
	return fn()
}

// PrepareOwnerRestore is called under WithOwnerLock before any live rename.
func PrepareOwnerRestore(root, staging string) error {
	o, err := readOwner(root)
	if err != nil || o.Install == "" {
		return err
	}
	if o.Scheme == "" && !time.Now().Before(o.Until) {
		if err := os.Remove(filepath.Join(root, ownerFile)); err != nil {
			return ownerUnavailable()
		}
		return syncDirectory(root)
	}
	incoming, err := Load(staging)
	if err != nil || incoming.InstallID != o.Install {
		return NewError(3, "owner_install_mismatch", "Restore a snapshot of this installation.")
	}
	return nil
}

func restoreInProgress(root string) bool {
	_, err := os.Lstat(filepath.Join(root, ".seenzus-gateway-restore"))
	return !errors.Is(err, os.ErrNotExist)
}

func ownerUnavailable() error {
	return NewError(4, "owner_unavailable", "Check local owner storage on the gateway host.")
}
func ownerDenied() error {
	return NewError(3, "owner_denied", "Check the account, password or setup code.")
}

// OwnerState never exposes the challenge or password verifier.
func OwnerState(root string) (claimed, pending bool, err error) {
	o, err := readOwner(root)
	return o.Scheme == ownerKDF, len(o.Challenge) > 0 && time.Now().Before(o.Until), err
}

// IssueOwnerCode is a host CLI operation only. A new window supersedes the last.
func IssueOwnerCode(root string) (string, error) {
	// An attempted approval against an empty directory must not leave a lock
	// file that would prevent a subsequent first installation.
	before, err := Load(root)
	if err != nil {
		return "", ownerUnavailable()
	}
	var code string
	err = WithOwnerLock(root, func() error {
		settings, e := Load(root)
		var a Auth
		if e != nil || restoreInProgress(root) || settings.InstallID == "" || settings.InstallID != before.InstallID || ReadPrivate(root, "daemon.json", &a) != nil || a.Admin == "" {
			return ownerUnavailable()
		}
		claimed, _, e := OwnerState(root)
		if e != nil {
			return e
		}
		if claimed {
			return NewError(3, "owner_exists", "The local owner is already configured.")
		}
		var digest []byte
		code, digest = newApproval()
		return atomicJSON(filepath.Join(root, ownerFile), ownerRecord{Install: settings.InstallID, Challenge: digest, Until: time.Now().UTC().Add(ownerWindow)})
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

func deriveOwner(password string, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, 600000, 32)
}

// AuthenticateOwner consumes the host approval and publishes the verifier in
// one atomic replacement. A concurrent CLI must never reissue after a claim.
func AuthenticateOwner(root, username, password, code string, setup bool) error {
	if !ownerName.MatchString(username) || len(password) > 512 || !utf8.ValidString(password) {
		return ownerDenied()
	}
	if !setup {
		o, e := readOwner(root)
		if e != nil {
			return e
		}
		if o.Scheme != ownerKDF || code != "" {
			return ownerDenied()
		}
		v, e := deriveOwner(password, o.Salt)
		if e != nil || subtle.ConstantTimeCompare(v, o.Verifier) != 1 || username != o.Username {
			return ownerDenied()
		}
		return nil
	}
	if utf8.RuneCountInString(strings.TrimSpace(password)) < 12 {
		return NewError(2, "owner_password", "Use at least 12 characters and at most 512 bytes.")
	}
	return WithOwnerLock(root, func() error {
		if restoreInProgress(root) {
			return ownerUnavailable()
		}
		o, e := readOwner(root)
		if e != nil {
			return e
		}
		h := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(code))))
		if o.Scheme != "" || !time.Now().Before(o.Until) || subtle.ConstantTimeCompare(h[:], o.Challenge) != 1 {
			return ownerDenied()
		}
		record := ownerRecord{Username: username, Install: o.Install, Scheme: ownerKDF, Salt: make([]byte, 16)}
		if _, e = rand.Read(record.Salt); e != nil {
			return ownerUnavailable()
		}
		if record.Verifier, e = deriveOwner(password, record.Salt); e != nil {
			return ownerUnavailable()
		}
		if !time.Now().Before(o.Until) {
			return ownerDenied()
		}
		if e = atomicJSON(filepath.Join(root, ownerFile), record); e != nil {
			// Replacement may already be visible after a directory sync failure.
			actual, readErr := readOwner(root)
			if readErr != nil || subtle.ConstantTimeCompare(actual.Verifier, record.Verifier) != 1 || syncDirectory(root) != nil {
				return ownerUnavailable()
			}
		}
		return nil
	})
}
