package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var invalidPending = config.NewError(4, "invalid_pending_install", "The pending integration or its local approval record is missing, unsafe or inconsistent.")
var mirrorLabel = regexp.MustCompile(`^mirror-[1-4]-[0-9a-f]{12}$`)

// Open each directory relative to its parent. Root alone permits in-tree
// links, so also check the entry type and identity of the opened directory.
func openDir(parent *os.Root, name string) (*os.Root, error) {
	st, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&(os.ModeIrregular|os.ModeSymlink) != 0 {
		return nil, invalidPending
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, invalidPending
	}
	held, err := dir.Stat(".")
	if err != nil || !os.SameFile(st, held) {
		dir.Close()
		return nil, invalidPending
	}
	return dir, nil
}

func regular(dir *os.Root, name string) (os.FileInfo, error) {
	st, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, invalidPending
	}
	return st, nil
}

func readLocalFile(dir *os.Root, name string, limit int64) ([]byte, error) {
	st, err := regular(dir, name)
	if err != nil || st.Size() > limit {
		return nil, invalidPending
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, invalidPending
	}
	defer f.Close()
	held, err := f.Stat()
	if err != nil || !held.Mode().IsRegular() || held.Size() > limit || !os.SameFile(st, held) {
		return nil, invalidPending
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) != held.Size() {
		return nil, invalidPending
	}
	return b, nil
}

func validLicenseURL(p Plan) bool {
	u, err := url.Parse(p.LicenseURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return false
	}
	rel, ok := strings.CutPrefix(p.LicenseURL, p.Repository+"/blob/"+p.Commit+"/")
	if !ok || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") ||
		strings.Contains(rel, "..") || strings.ContainsFunc(rel, unicode.IsControl) {
		return false
	}
	name := strings.TrimPrefix(strings.ToLower(rel), "custom_components/"+p.Domain+"/")
	return slices.Contains(licenseNames, name)
}

func readRecord(dir *os.Root, domain string) (Plan, error) {
	// Allow for JSON escaping of the original license.
	b, err := readLocalFile(dir, provenance, 2<<20)
	var p Plan
	if err != nil || !utf8.Valid(b) || json.Unmarshal(b, &p) != nil || p.Domain != domain ||
		!commitPattern.MatchString(p.Commit) || strings.ToLower(p.Commit) != p.Commit {
		return Plan{}, invalidPending
	}
	repo, err := repository(p.Repository)
	if err != nil || p.Repository != "https://github.com/"+repo || !validLicenseURL(p) {
		return Plan{}, invalidPending
	}
	// Records predating archive verification have none of these fields.
	if p.ArchiveSHA256 != "" || p.DownloadSource != "" || p.Integrity != "" {
		if !digestPattern.MatchString(p.ArchiveSHA256) ||
			(p.DownloadSource != "github" && !mirrorLabel.MatchString(p.DownloadSource)) ||
			(p.Integrity != "catalog" && !(p.Integrity == "github-preview" && p.DownloadSource == "github")) {
			return Plan{}, invalidPending
		}
	}
	diskLicense, err := readLocalFile(dir, ".seenzus-gateway-license", maxLicense)
	if err != nil || !validLicenseText(diskLicense) || strings.TrimSpace(p.LicenseText) == "" || string(diskLicense) != p.LicenseText {
		return Plan{}, invalidPending
	}
	digest := sha256.Sum256(diskLicense)
	if p.LicenseSHA256 != hex.EncodeToString(digest[:]) {
		return Plan{}, invalidPending
	}
	p.recordSHA = hashBytes(b)
	// Present the current notice for a trial installation. The receipt and
	// tree must still match the original bytes, including the trial notice.
	if domain == availability.XiaomiHome && p.Installed && !p.DryRun && p.Notice == TrialNotice {
		p.Notice = xiaomiNotice()
	}
	return p, nil
}

func (c *Catalog) resume(ctx context.Context, dir *os.Root, plan Plan, entry Integration, args map[string]any) (any, error) {
	for _, key := range []string{"repository", "repo"} {
		if raw := arg(args, key); raw != "" {
			repo, err := repository(raw)
			if err != nil || "https://github.com/"+repo != plan.Repository {
				return nil, invalidPending
			}
		}
	}
	for _, key := range []string{"ref", "version", "commit"} {
		if value, supplied := args[key]; supplied && value != "" && value != plan.Commit {
			return nil, config.NewError(3, "approval_changed", "Finish activating the previously approved commit before selecting a different ref.")
		}
	}
	// A newer catalog version does not supersede a published pending version.
	// A conflicting pin for this exact version must never be ignored.
	if entry.ArchiveSHA256 != "" && entry.Version == plan.Commit && (entry.Repository != plan.Repository || (plan.ArchiveSHA256 != "" && plan.ArchiveSHA256 != entry.ArchiveSHA256)) {
		return nil, changedTree
	}
	a, err := c.pendingApproval(ctx, dir, &plan, entry)
	if err != nil {
		return nil, err
	}
	dry, _ := args["dry_run"].(bool)
	plan.DryRun, plan.Installed = dry, !dry
	if dry {
		if err := a.verify(ctx, dir, plan.recordSHA); err != nil {
			return nil, err
		}
		return plan, nil
	}
	if args["yes"] != true {
		return nil, config.NewError(3, "confirmation_required", "Review and confirm the pending installation.")
	}
	if arg(args, "approved_commit") != plan.Commit || arg(args, "approved_license_sha256") != plan.LicenseSHA256 || arg(args, "approved_archive_sha256") != plan.ArchiveSHA256 {
		return nil, config.NewError(3, "approval_changed", "The approval does not match the pending installation.")
	}
	return c.activate(ctx, dir, plan, false, a)
}

// A nil directory means no manifest. A non-nil plan always comes with
// the still-open directory containing the marker, ready for activation.
func localInstall(root, domain string) (*os.Root, *Plan, error) {
	if !domainPattern.MatchString(domain) {
		return nil, nil, invalidPending
	}
	dir, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, name := range []string{"engine", "custom_components", domain} {
		child, err := openDir(dir, name)
		dir.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		dir = child
	}
	_, markerErr := regular(dir, pending)
	_, manifestErr := regular(dir, "manifest.json")
	if errors.Is(markerErr, os.ErrNotExist) {
		if _, err := regular(dir, provenance); err != nil && !errors.Is(err, os.ErrNotExist) {
			dir.Close()
			return nil, nil, err
		}
		if manifestErr != nil {
			dir.Close()
			if errors.Is(manifestErr, os.ErrNotExist) {
				return nil, nil, nil
			}
			return nil, nil, manifestErr
		}
		return dir, nil, nil
	}
	if markerErr != nil || manifestErr != nil {
		dir.Close()
		return nil, nil, invalidPending
	}
	plan, err := readRecord(dir, domain)
	if err != nil {
		dir.Close()
		return nil, nil, err
	}
	return dir, &plan, nil
}

// MatchesInstalledRelease checks the active installation record, not the
// contents of the running engine. Never trust runtime text on this basis.
func MatchesInstalledRelease(root, domain, repository, commit, archive string) bool {
	dir, pending, err := localInstall(root, domain)
	if err != nil || dir == nil {
		return false
	}
	defer dir.Close()
	if pending != nil || archive == "" {
		return false
	}
	p, err := readRecord(dir, domain)
	return err == nil && p.Installed && !p.DryRun && p.Repository == repository && p.Commit == commit && p.ArchiveSHA256 == archive
}

// ActivationPending distinguishes an absent manifest (os.ErrNotExist) from
// an invalid pending installation, which must never trigger a fresh download.
func ActivationPending(root, domain string) (bool, error) {
	dir, plan, err := localInstall(root, domain)
	if err != nil {
		return false, err
	}
	if dir == nil {
		return false, os.ErrNotExist
	}
	defer dir.Close()
	return plan != nil, nil
}
