package hostmap

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"runtime"

	"golang.org/x/sys/windows"
)

// The journal stores a unique name, not a path or executable input. Only the
// original installer creates the objects. A reboot or loss of all handles
// voids the grant. A surviving helper must hold both handles and the mutex
// through Replace, so replay can revoke before observing the hosts file.
type writeLease struct {
	id           string
	mutex, grant windows.Handle
}

func newWriteLease() (*writeLease, error) {
	var b [16]byte
	rand.Read(b[:])
	l := &writeLease{id: hex.EncodeToString(b[:])}
	m, g := leaseNames(l.id)
	var err error
	l.mutex, err = windows.CreateMutex(nil, false, m)
	if err == nil {
		l.grant, err = windows.CreateEvent(nil, 1, 1, g)
	}
	if err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

func leaseNames(id string) (*uint16, *uint16) {
	base := `Global\SeenzusGatewayHosts-` + id
	m, _ := windows.UTF16PtrFromString(base + "-lock")
	g, _ := windows.UTF16PtrFromString(base + "-grant")
	return m, g
}

func (l *writeLease) close() {
	if l.grant != 0 {
		windows.CloseHandle(l.grant)
		l.grant = 0
	}
	if l.mutex != 0 {
		windows.CloseHandle(l.mutex)
		l.mutex = 0
	}
}

// Revoke blocks behind an in-flight replacement. On timeout or access
// failure the caller must keep the journal for another recovery attempt.
func Revoke(id string) error {
	if id == "" {
		return nil
	}
	b, err := hex.DecodeString(id)
	if err != nil || len(b) != 16 || hex.EncodeToString(b) != id {
		return errors.New("invalid hosts lease")
	}
	m, g := leaseNames(id)
	mutex, err := windows.OpenMutex(windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE, false, m)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(mutex)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	result, err := windows.WaitForSingleObject(mutex, 30000)
	if err != nil {
		return err
	}
	if result != windows.WAIT_OBJECT_0 && result != windows.WAIT_ABANDONED {
		return errors.New("hosts replacement still in progress")
	}
	defer windows.ReleaseMutex(mutex)
	grant, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, g)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(grant)
	return windows.ResetEvent(grant)
}
