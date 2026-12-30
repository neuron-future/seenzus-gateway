package config

import (
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
)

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
	p := LANPolicy{fields["listen"], fields["certificate"], fields["key"]}
	addr, err := LANListen(p.Listen)
	if err != nil {
		return LANPolicy{}, invalid
	}
	if len(fields) == 1 && addr.Addr().Is4() {
		return p, nil
	}
	if len(fields) != 3 || !filepath.IsAbs(p.Certificate) || !filepath.IsAbs(p.Key) || p.Certificate == p.Key {
		return LANPolicy{}, invalid
	}
	return p, nil
}

// Keep the host's signing identity out of private/, which is replaced by
// portable restores. The daemon owns this directory exclusively. An existing
// directory with missing or unsafe contents must never silently change trust.
func ReadLANIdentity(root string, dst any) (bool, error) {
	dir := filepath.Join(root, "lan-tls")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	invalid := errors.New("invalid LAN identity storage")
	if err != nil || !info.IsDir() || !lanPathSafe(dir, info) {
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
	dir := filepath.Join(root, "lan-tls")
	if first {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err := protect(dir); err != nil {
			return err
		}
	}
	if err := atomicJSON(filepath.Join(dir, "identity.json"), identity); err != nil {
		return err
	}
	return syncDirectory(root)
}
