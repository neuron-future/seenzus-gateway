package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const cleanupDashboardArg = "__cleanup-ui-handoff"
const handoffDir = "browser-handoff"

// Ticket validity is capped by the gateway. The disk copy is only needed long
// enough for a cold browser launch to read it.
const handoffLifetime = 90 * time.Second

var handoffName = regexp.MustCompile(`^open-[a-f0-9]{64}\.html$`)

func openBrowser(target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	if u.Fragment == "" {
		return openResource(target)
	}
	if !ticketFragment.MatchString("#" + u.Fragment) {
		return errors.New("invalid dashboard fragment")
	}
	home, err := config.Home()
	if err != nil {
		return err
	}
	return openHandoff(home, target, openResource, scheduleDashboardCleanup)
}

func openHandoff(home, target string, launch func(string) error, schedule func(home, name string) error) error {
	dir := filepath.Join(home, handoffDir)
	// RestrictDir sets a protected owner/SYSTEM ACL on Windows and mode 0700
	// on Unix before creating any file. The directory is outside gateway backups.
	if err := config.RestrictDir(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = sweepHandoffs(root); err != nil {
		return err
	}
	id, err := config.Random()
	if err != nil {
		return err
	}
	name := "open-" + id + ".html"
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		file.Close()
		if err != nil && !errors.Is(err, errLaunchPending) {
			_ = root.Remove(name)
		}
	}()
	// Start the janitor before writing the credential. A crash before this point
	// can only leave an empty file. No argument or environment value contains it.
	if err = schedule(home, name); err != nil {
		return err
	}
	encoded, err := json.Marshal(target)
	if err != nil {
		return err
	}
	script := "location.replace(" + string(encoded) + ");"
	digest := sha256.Sum256([]byte(script))
	body := "<!doctype html><meta charset=utf-8><meta name=referrer content=no-referrer>" +
		"<meta http-equiv=Content-Security-Policy content=\"default-src 'none'; base-uri 'none'; form-action 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'\">" +
		"<title>seenzus-gateway</title><script>" + script + "</script>"
	if _, err = file.WriteString(body); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	// All platform openers receive only the nonsecret local pathname, including
	// ShellExecute, which may pass its argument to a newly launched browser.
	err = launch(filepath.Join(dir, name))
	return err
}

func sweepHandoffs(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !handoffName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if time.Since(info.ModTime()) >= handoffLifetime {
			if err = root.Remove(e.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
func scheduleDashboardCleanup(home, name string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, cleanupDashboardArg, name)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_HOME="+home)
	detach(cmd)
	if err = cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
func cleanDashboardFile(ctx context.Context, name string) int {
	if !handoffName.MatchString(name) {
		return 2
	}
	home, err := config.Home()
	if err != nil {
		return 1
	}
	dir := filepath.Join(home, handoffDir)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return 1
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 1
	}
	defer root.Close()
	return expireHandoff(ctx, root, name, handoffLifetime)
}
func expireHandoff(ctx context.Context, root *os.Root, name string, lifetime time.Duration) int {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil || !info.Mode().IsRegular() {
		return 1
	}
	timer := time.NewTimer(time.Until(info.ModTime().Add(lifetime)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	// Browsers can briefly hold the file open on Windows. Never remove a
	// replacement file that merely reused the same spelling.
	for attempt := 0; attempt < 6; attempt++ {
		current, e := root.Lstat(name)
		if errors.Is(e, os.ErrNotExist) {
			return 0
		}
		if e != nil || !os.SameFile(info, current) {
			return 1
		}
		if e = root.Remove(name); e == nil || errors.Is(e, os.ErrNotExist) {
			return 0
		}
		time.Sleep(time.Second)
	}
	return 1
}
