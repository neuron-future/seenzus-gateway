package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

// Only the package-specific value owned by this shell can be consumed.
// The desktop lock serializes read/compare/write across launches.
type loginEntry interface {
	read() (string, error)
	put(string) error
	remove() error
}

type resume struct {
	entry         loginEntry
	path, command string
	image         []byte
}

var errConflict = errors.New("unexpected pending desktop installation")

func newResume(dir string, image []byte, entry loginEntry) (*resume, error) {
	digest := sha256.Sum256(image)
	path := filepath.Join(dir, hex.EncodeToString(digest[:])+".exe")
	command := `"` + path + `" --resume`
	if len(image) == 0 || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.ContainsAny(path, "%\"\r\n\x00") || strings.HasPrefix(path, `\\`) || len(utf16.Encode([]rune(command))) >= 260 {
		return nil, errConflict
	}
	return &resume{entry, path, command, image}, nil
}

func (r *resume) arm() error {
	value, err := r.entry.read()
	if err != nil {
		return err
	}
	if value != "" && value != r.command {
		return errConflict
	}
	// Publish a complete, immutable-name copy in the private per-user folder.
	// Never depend on the Downloads directory surviving a reboot.
	if _, err = os.Lstat(r.path); errors.Is(err, os.ErrNotExist) {
		tmp, e := os.CreateTemp(filepath.Dir(r.path), "setup-*")
		if e != nil {
			return e
		}
		defer os.Remove(tmp.Name())
		if _, e = tmp.Write(r.image); e == nil {
			e = tmp.Sync()
		}
		if closeErr := tmp.Close(); e == nil {
			e = closeErr
		}
		if e != nil {
			return e
		}
		if e = os.Link(tmp.Name(), r.path); e != nil {
			return e
		}
	}
	st, err := os.Lstat(r.path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(r.image)) {
		return errConflict
	}
	data, err := os.ReadFile(r.path)
	if err != nil || sha256.Sum256(data) != sha256.Sum256(r.image) {
		return installer.ErrIntegrity
	}
	if value == r.command {
		return nil
	}
	return r.entry.put(r.command)
}

func (r *resume) check() error {
	value, err := r.entry.read()
	if err != nil {
		return err
	}
	if value != r.command {
		return errConflict
	}
	return nil
}

func (r *resume) disarm() error {
	value, err := r.entry.read()
	if err != nil || value == "" {
		return err
	}
	if value != r.command {
		return errConflict
	}
	return r.entry.remove()
}

type windowsResume struct {
	hook    *resume
	confirm dialog
}

func (p windowsResume) ArmResume(context.Context) error    { return p.hook.arm() }
func (p windowsResume) DisarmResume(context.Context) error { return p.hook.disarm() }
func (p windowsResume) ConfirmEnable() bool {
	return p.confirm("启用 WSL 2 和虚拟机平台需要 Windows 管理员授权。只在系统 UAC 窗口中确认。可能需要重启，安装器不会自动重启。是否继续？", true)
}
