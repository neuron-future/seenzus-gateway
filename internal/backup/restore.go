package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/mountguard"
)

const transaction = ".seenzus-gateway-restore"

// RestoreCommitted is the decision point shared by the filesystem transaction
// and the runtime recovery plan. The daemon holds the root lock while reading it.
func RestoreCommitted(base string) (bool, error) {
	st, err := os.Lstat(filepath.Join(base, transaction, "committed"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, errors.New("invalid restore commit marker")
	}
	return true, nil
}

// Detach the whole finished transaction before removing anything in it. An
// interrupt during recursive cleanup must never erase "committed" while an
// old plan and old data still look eligible for rollback.
func finishTransaction(base string) error {
	old := filepath.Join(base, transaction)
	done := filepath.Join(base, transaction+"-finished")
	if err := mountguard.Check(base, transaction); err != nil {
		return err
	}
	if err := os.Rename(old, done); err != nil {
		return err
	}
	return mountguard.Remove(base, transaction+"-finished")
}

func verify(ctx context.Context, f *os.File, id, tag string, signing []byte) error {
	mac := hmac.New(sha256.New, signing)
	fmt.Fprintln(mac, id)
	if _, err := io.Copy(mac, contextReader{ctx, f}); err != nil {
		return err
	}
	expected, err := hex.DecodeString(tag)
	if err != nil || !hmac.Equal(mac.Sum(nil), expected) {
		return errors.New("snapshot authentication failed")
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

func (m *Manager) restore(ctx context.Context, id string, dry bool) (_ any, resultErr error) {
	items, err := m.list()
	if err != nil {
		return nil, err
	}
	var selected Info
	for _, item := range items {
		if item.ID == id {
			if selected.ID != "" {
				return nil, errors.New("ambiguous snapshot ID")
			}
			selected = item
		}
	}
	if selected.ID == "" {
		return nil, errors.New("backup not found")
	}
	dir := filepath.Join(m.root, "backups")
	signing, err := key(dir, false)
	if err != nil {
		return nil, err
	}
	f, err := regular(filepath.Join(dir, selected.File))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tag := namePattern.FindStringSubmatch(selected.File)[2]
	if err = verify(ctx, f, id, tag, signing); err != nil {
		return nil, err
	}
	if dry {
		return map[string]any{"id": id, "dry_run": true, "authenticated": true}, nil
	}

	if err = recoverFiles(m.root); err != nil {
		return nil, err
	}
	txn := filepath.Join(m.root, transaction)
	if err = os.Mkdir(txn, 0700); err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			if err := mountguard.Remove(m.root, transaction); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore cleanup pending: %w", err))
			}
		}
	}()
	incoming := filepath.Join(txn, "new")
	old := filepath.Join(txn, "old")
	if err = os.Mkdir(incoming, 0700); err != nil {
		return nil, err
	}
	if err = os.Mkdir(old, 0700); err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, signing)
	fmt.Fprintln(mac, id)
	tee := io.TeeReader(f, mac)
	if err = extract(ctx, tee, incoming); err != nil {
		return nil, err
	}
	if _, err = io.Copy(io.Discard, contextReader{ctx, tee}); err != nil {
		return nil, err
	}
	if hex.EncodeToString(mac.Sum(nil)) != tag {
		return nil, errors.New("snapshot changed during restore")
	}
	if err = prepareRestoredLock(incoming); err != nil {
		return nil, err
	}

	if err = m.stop(ctx); err != nil {
		return nil, errors.Join(err, m.restart(ctx))
	}
	if m.PrepareRestore != nil {
		if err = m.PrepareRestore(incoming); err != nil {
			return nil, errors.Join(err, m.restart(ctx))
		}
	}
	if err = config.PrepareOwnerRestore(m.root, incoming); err != nil {
		return nil, errors.Join(err, m.restart(ctx))
	}
	present := make(map[string]bool, len(managed))
	for _, name := range managed {
		st, err := os.Lstat(filepath.Join(m.root, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(err, m.restart(ctx))
		}
		if err == nil && !st.Mode().IsRegular() && !st.IsDir() {
			return nil, errors.Join(errors.New("unsupported live component"), m.restart(ctx))
		}
		present[name] = err == nil
	}
	// Include the final PrepareRestore edits and retained host files. No
	// journal or live rename may precede admission of the resulting tree.
	if err = validateRestore(m.root, incoming); err != nil {
		return nil, errors.Join(err, m.restart(ctx))
	}
	if err = writeJournal(txn, present); err != nil {
		return nil, errors.Join(err, m.restart(ctx))
	}
	// From here a crash must leave the journal available at the next startup.
	cleanup = false
	commitErr := replace(ctx, m.root, txn, present)
	if commitErr == nil {
		// A crash after service startup must keep a fully swapped filesystem.
		commitErr = writeRecord(txn, "committed", []byte("1"))
	}
	if commitErr == nil {
		if err = m.restart(ctx); err == nil {
			if err = finishTransaction(m.root); err != nil {
				return nil, fmt.Errorf("snapshot restored; old snapshot cleanup is pending: %w", err)
			}
			return selected, nil
		}
		commitErr = err
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
		defer cancel()
		if stopErr := m.stop(recovery); stopErr != nil {
			return nil, errors.Join(commitErr, errors.New("restored services could not stop; previous data retained in restore journal"))
		}
		if err = os.Remove(filepath.Join(txn, "committed")); err != nil {
			return nil, errors.Join(commitErr, err)
		}
	}
	if err = recoverFiles(m.root); err != nil {
		return nil, errors.Join(commitErr, err)
	}
	return nil, errors.Join(commitErr, m.restart(ctx))
}

func writeJournal(txn string, present map[string]bool) error {
	data, err := json.Marshal(present)
	if err != nil {
		return err
	}
	return writeRecord(txn, "plan", data)
}

func writeRecord(txn, name string, data []byte) error {
	tmp, err := os.OpenFile(filepath.Join(txn, name+".tmp"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(txn, name))
}

func replace(ctx context.Context, base, txn string, present map[string]bool) error {
	for _, name := range managed {
		if err := ctx.Err(); err != nil {
			return err
		}
		live := filepath.Join(base, name)
		if present[name] {
			if err := os.Rename(live, filepath.Join(txn, "old", name)); err != nil {
				return err
			}
		}
		staged := filepath.Join(txn, "new", name)
		if _, err := os.Lstat(staged); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Rename(staged, live); err != nil {
			return err
		}
	}
	return nil
}

// Recover finishes an interrupted local restore. Call before loading gateway
// configuration on startup. Only a complete replacement can carry "committed".
func Recover(base string) error {
	// Avoid creating an owner lock in a not-yet-initialized data directory.
	if _, err := os.Lstat(filepath.Join(base, transaction)); errors.Is(err, os.ErrNotExist) {
		if _, err = os.Lstat(filepath.Join(base, transaction+"-finished")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return config.WithOwnerLock(base, func() error { return recoverFiles(base) })
}

func recoverFiles(base string) error {
	if _, err := os.Lstat(filepath.Join(base, transaction+"-finished")); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		if err := mountguard.Remove(base, transaction+"-finished"); err != nil {
			return err
		}
	}
	txn := filepath.Join(base, transaction)
	if err := plainDir(txn); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := mountguard.Check(base, transaction); err != nil {
		return err
	}
	if committed, err := RestoreCommitted(base); err != nil {
		return err
	} else if committed {
		return finishTransaction(base)
	}
	raw, err := os.ReadFile(filepath.Join(txn, "plan"))
	if errors.Is(err, os.ErrNotExist) {
		return mountguard.Remove(base, transaction)
	}
	if err != nil {
		return err
	}
	var present map[string]bool
	if json.Unmarshal(raw, &present) != nil || len(present) != len(managed) {
		return errors.New("invalid local restore journal; recovery requires administrator")
	}
	for _, name := range managed {
		if _, ok := present[name]; !ok {
			return errors.New("incomplete restore journal")
		}
	}
	if err = mountguard.Check(base, managed...); err != nil {
		return err
	}
	for _, name := range managed {
		live, old := filepath.Join(base, name), filepath.Join(txn, "old", name)
		if !present[name] {
			if err = mountguard.Remove(base, name); err != nil {
				return err
			}
			continue
		}
		if _, err = os.Lstat(old); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err = mountguard.Remove(base, name); err != nil {
			return err
		}
		if err = os.Rename(old, live); err != nil {
			return err
		}
	}
	return finishTransaction(base)
}
