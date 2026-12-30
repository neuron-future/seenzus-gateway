package config

import (
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const lanIdentityDir = "lan-tls"

// ErrLANIdentityBusy signals a possible reader conflict at replacement only.
var ErrLANIdentityBusy = errors.New("LAN identity busy")

// Exporting the public certificate must not run the startup data migration.
func LANRootSafe(root string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && lanPathSafe(root, info)
}

// LANPolicy is shared by offline provisioning and the running daemon.
// Only omission of BOTH path fields opts in to local issuance.
type LANPolicy struct {
	Listen, Certificate, Key string
}

func ParseLANPolicy(data []byte) (LANPolicy, error) {
	var fields map[string]string
	invalid := errors.New("invalid LAN settings")
	if json.Unmarshal(data, &fields) != nil {
		return LANPolicy{}, invalid
	}
	// Legacy external policies decoded into a tagged struct. Preserve case
	// folding and combined PEMs, but never infer auto mode from old aliases.
	var p LANPolicy
	switch len(fields) {
	case 1:
		p.Listen = fields["listen"]
	case 3:
		// Exactly three fields must fill three distinct slots. A folded
		// duplicate therefore always leaves a required value missing.
		for name, value := range fields {
			switch {
			case strings.EqualFold(name, "listen"):
				p.Listen = value
			case strings.EqualFold(name, "certificate"):
				p.Certificate = value
			case strings.EqualFold(name, "key"):
				p.Key = value
			default:
				return LANPolicy{}, invalid
			}
		}
		if !filepath.IsAbs(p.Certificate) || !filepath.IsAbs(p.Key) {
			return LANPolicy{}, invalid
		}
	default:
		return LANPolicy{}, invalid
	}
	addr, err := LANListen(p.Listen)
	if err != nil || len(fields) == 1 && !addr.Addr().Is4() {
		return LANPolicy{}, invalid
	}
	return p, nil
}

// Keep the host's signing identity out of private/, which is replaced by
// portable restores. The daemon owns this directory exclusively. An existing
// directory with missing or unsafe contents must never silently change trust.
func ReadLANIdentity(root string, dst any) (bool, error) {
	dir := filepath.Join(root, lanIdentityDir)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	invalid := errors.New("invalid LAN identity storage")
	if err != nil || !info.IsDir() || !lanPathSafe(dir, info) || !lanMountSafe(root) {
		return false, invalid
	}
	path := filepath.Join(dir, "identity.json")
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 || !lanPathSafe(path, info) {
		return false, invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return false, invalid
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(info, st) {
		return false, invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(data) > 16384 || json.Unmarshal(data, dst, json.RejectUnknownMembers(true)) != nil {
		return false, invalid
	}
	return true, nil
}

func WriteLANIdentity(root string, first bool, identity any) error {
	dest := filepath.Join(root, lanIdentityDir)
	dir := dest
	if first {
		// Publish the protected directory and its complete record together.
		// An interrupted attempt never looks like a damaged published CA.
		var err error
		dir, err = os.MkdirTemp(root, ".lan-tls-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := protect(dir); err != nil {
			return err
		}
	}
	if err := publishJSON(filepath.Join(dir, "identity.json"), identity, (*os.File).Sync, syncDirectory, replaceLANJSON); err != nil {
		return err
	}
	if first {
		if err := os.Rename(dir, dest); err != nil {
			return err
		}
	}
	return syncDirectory(root)
}
