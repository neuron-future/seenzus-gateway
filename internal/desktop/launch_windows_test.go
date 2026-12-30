package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

func TestSetupLockFailure(t *testing.T) {
	dir := t.TempDir()
	lock, err := setupLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if _, err := setupLock(dir); !errors.Is(err, errConflict) {
		t.Fatal("lock contention did not report a conflict")
	}
	// A file in place of the parent directory forces an open error.
	invalid := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(invalid, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = setupLock(invalid)
	var step *installer.StepError
	if !errors.As(err, &step) || step.Step != "lock" || errors.Unwrap(err) == nil || errors.Is(err, errConflict) {
		t.Fatal("lock open error was lost")
	}
	if msg := failureAdvice(err, dir); !strings.Contains(msg, "lock/") || !strings.Contains(msg, "%LOCALAPPDATA%") || strings.Contains(msg, dir) {
		t.Fatal("lock error missing redacted advice")
	}
}
