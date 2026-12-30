package catalog

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const maxDownload = int64(64 << 20)
const maxExpanded = uint64(192 << 20)
const maxLicense = 256 << 10
const provenance = ".seenzus-gateway-install.json"
const pending = ".seenzus-gateway-activation-pending"

const LicenseNotice = "Review the terms in the original upstream license before installation."
const NoncommercialNotice = "This integration has non-commercial or personal-use restrictions. Review the original license."

var licenseNames = []string{"license", "license.md", "license.txt", "licence", "licence.md", "licence.txt", "copying", "copying.txt"}

func validLicenseText(data []byte) bool {
	text := string(data)
	return utf8.Valid(data) && !strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\r") && !strings.ContainsFunc(text, func(r rune) bool {
		return r != '\r' && r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r))
	})
}

func (c *Catalog) checkEntries(ctx context.Context) error {
	if c.CheckEntries != nil {
		return c.CheckEntries(ctx)
	}
	return nil
}

func (c *Catalog) activate(ctx context.Context, dir *os.Root, plan Plan, first bool, a approval) (any, error) {
	if c.Activate == nil {
		return nil, config.NewError(4, "activation_unavailable", "Start the managed engine before resuming installation.")
	}
	check := func() error {
		current, record, err := localInstall(c.root, plan.Domain)
		if current != nil {
			defer current.Close()
		}
		if err != nil || record == nil || record.recordSHA != plan.recordSHA {
			return changedTree
		}
		held, err := dir.Stat(".")
		now, e := current.Stat(".")
		if err != nil || e != nil || !os.SameFile(held, now) {
			return changedTree
		}
		return nil
	}
	verify := func(ctx context.Context) error {
		if err := a.verify(ctx, dir, plan.recordSHA); err != nil {
			return err
		}
		return check()
	}
	if err := verify(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.BeginActivation != nil {
		var release func()
		ctx, release = c.BeginActivation()
		defer release()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := c.checkEntries(ctx); err != nil {
		return nil, err
	}
	beforeEffect := func(ctx context.Context) error {
		if err := verify(ctx); err != nil {
			return err
		}
		return c.checkEntries(ctx)
	}
	if err := c.Activate(Activation{Context: ctx, Domain: plan.Domain, ConfigFlow: plan.ConfigFlow, FirstInstall: first, Verify: beforeEffect}); err != nil {
		return nil, err
	}
	// Discovery or restart and pool resync may have taken minutes. Bind the
	// result to the original approval and recheck the held tree and live path
	// before consuming the marker through that same directory handle.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.recheckApproval(plan, a); err != nil {
		return nil, err
	}
	if err := verify(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := dir.Remove(pending); err != nil {
		return nil, err
	}
	return plan, nil
}

func (c *Catalog) download(ctx context.Context, sources []archiveSource, repo string, plan Plan, approvedLicense, approvedArchive string) (any, error) {
	commit := plan.Commit
	if err := os.MkdirAll(c.root, 0700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(c.root, ".plugin-download-")
	if err != nil {
		return nil, err
	}
	defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
	n, err := c.fetchArchive(ctx, sources, repo, &plan, tmp, approvedArchive)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return nil, config.NewError(4, "archive_invalid", plan.DownloadSource+": invalid ZIP")
	}
	layout, err := inspectZIP(zr, plan.Domain, commit)
	if err != nil {
		return nil, config.NewError(4, "archive_invalid", plan.DownloadSource+": "+err.Error())
	}
	plan.ConfigFlow = layout.configFlow
	plan.LicenseURL = plan.Repository + "/blob/" + commit + "/" + layout.licenseName
	plan.LicenseText = string(layout.license)
	digest := sha256.Sum256(layout.license)
	plan.LicenseSHA256 = hex.EncodeToString(digest[:])
	plan.Noncommercial = plan.Noncommercial || layout.noncommercial
	plan.Notice = LicenseNotice
	if plan.Noncommercial {
		plan.Notice = NoncommercialNotice
	}
	if plan.Domain == availability.XiaomiHome {
		plan.Notice = xiaomiNotice()
		if err := checkXiaomiPlan(plan); err != nil {
			return nil, err
		}
	}
	if plan.DryRun {
		return plan, nil
	}
	if approvedLicense != plan.LicenseSHA256 {
		return nil, config.NewError(3, "approval_changed", "The license differs from the approved text. Review it again before installation.")
	}

	base, err := os.OpenRoot(c.root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	engine, err := subdir(base, "engine")
	if err != nil {
		return nil, err
	}
	defer engine.Close()
	plugins, err := subdir(engine, "custom_components")
	if err != nil {
		return nil, err
	}
	defer plugins.Close()
	if _, err = plugins.Lstat(plan.Domain); err == nil {
		existing, err := openDir(plugins, plan.Domain)
		if err != nil {
			return nil, errors.New("integration destination already exists")
		}
		defer existing.Close()
		// Never consume a pending marker that appeared during the download.
		if _, err := regular(existing, pending); !errors.Is(err, os.ErrNotExist) {
			return nil, invalidPending
		}
		old, err := readRecord(existing, plan.Domain)
		if err == nil && old.Repository == plan.Repository && old.Commit == commit && old.LicenseSHA256 == plan.LicenseSHA256 &&
			(old.ArchiveSHA256 == plan.ArchiveSHA256 || (old.ArchiveSHA256 == "" && plan.Integrity == "github-preview")) {
			if plan.Domain == availability.XiaomiHome {
				if checkXiaomiPlan(old) != nil || c.verifyXiaomiTree(ctx, existing, old) != nil {
					return nil, changedTree
				}
			}
			return old, nil
		}
		return nil, errors.New("integration destination already exists with different or unmanaged contents")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	staging := ".seenzus-gateway-install-" + hex.EncodeToString(nonce[:])
	if err = plugins.Mkdir(staging, 0700); err != nil {
		return nil, err
	}
	defer plugins.RemoveAll(staging)
	dest, err := openDir(plugins, staging)
	if err != nil {
		return nil, err
	}
	err = layout.extract(ctx, dest)
	plan.Installed = true
	var source []byte
	var proof approval
	if err == nil {
		source, err = json.Marshal(plan)
		if err == nil {
			err = dest.WriteFile(provenance, source, 0600)
		}
	}
	if err == nil && c.Activate != nil {
		err = dest.WriteFile(pending, nil, 0600)
		if err == nil {
			plan.recordSHA = hashBytes(source)
			proof, err = layout.approval(ctx, dest, source)
		}
		if err == nil {
			err = config.WritePrivate(c.root, receiptName(plan.Domain), proof)
		}
	}
	err = errors.Join(err, dest.Close(), ctx.Err())
	if err != nil {
		return nil, err
	}
	if err = c.checkEntries(ctx); err != nil {
		return nil, err
	}
	if err = plugins.Rename(staging, plan.Domain); err != nil {
		return nil, errors.New("could not publish integration directory")
	}
	if c.Activate == nil {
		return plan, nil
	}
	dir, err := openDir(plugins, plan.Domain)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return c.activate(ctx, dir, plan, true, proof)
}

func subdir(root *os.Root, name string) (*os.Root, error) {
	err := root.Mkdir(name, 0700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return openDir(root, name)
}

type zipLayout struct {
	files         []*zip.File
	prefix        string
	license       []byte
	licenseName   string
	noncommercial bool
	configFlow    bool
}

func readEntry(f *zip.File, max int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(max) {
		return nil, errors.New("upstream metadata exceeds size limit")
	}
	r, err := f.Open()
	if err != nil {
		return nil, errors.New("invalid upstream metadata")
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, errors.New("invalid upstream metadata")
	}
	return b, nil
}

func inspectZIP(zr *zip.Reader, domain, commit string) (zipLayout, error) {
	var l zipLayout
	if len(zr.File) > 30000 {
		return l, errors.New("too many files in integration repository")
	}
	var wrapper string
	files := map[string]*zip.File{}
	seen := map[string]bool{}
	for _, f := range zr.File {
		name := strings.TrimSuffix(f.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") {
			return l, errors.New("invalid path in upstream ZIP")
		}
		if _, err := filepath.Localize(name); err != nil {
			return l, errors.New("unsupported ZIP filename")
		}
		fold := strings.ToLower(name)
		if seen[fold] {
			return l, errors.New("duplicate path in upstream ZIP")
		}
		seen[fold] = true
		top, rel, _ := strings.Cut(name, "/")
		if wrapper == "" {
			wrapper = top
		}
		if wrapper != top || !strings.HasSuffix(top, "-"+commit) {
			return l, errors.New("archive does not match the resolved commit")
		}
		if rel != "" && !f.FileInfo().IsDir() {
			files[rel] = f
		}
	}
	manifest := "custom_components/" + domain + "/manifest.json"
	if files[manifest] == nil {
		manifest = "manifest.json"
	}
	mf := files[manifest]
	if mf == nil {
		return l, errors.New("no matching integration manifest")
	}
	b, err := readEntry(mf, 128<<10)
	if err != nil {
		return l, err
	}
	var declared struct {
		Domain     string `json:"domain"`
		Version    string `json:"version"`
		ConfigFlow bool   `json:"config_flow"`
	}
	if json.Unmarshal(b, &declared) != nil || declared.Domain != domain || declared.Version == "" {
		return l, errors.New("invalid or mismatched custom integration manifest")
	}
	inner := strings.TrimSuffix(manifest, "manifest.json")
	l.configFlow = declared.ConfigFlow
	if l.configFlow && files[inner+"config_flow.py"] == nil && files[inner+"config_flow/__init__.py"] == nil {
		return l, errors.New("declared config flow module is missing")
	}
	l.prefix = wrapper + "/" + inner
	// An integration inside a monorepo may have more specific terms.
	byLower := make(map[string]*zip.File, len(files))
	for name, f := range files {
		byLower[strings.ToLower(name)] = f
	}
	for _, prefix := range []string{inner, ""} {
		for _, candidate := range licenseNames {
			if f := byLower[prefix+candidate]; f != nil {
				if !f.Mode().IsRegular() {
					return l, errors.New("license must be a regular file")
				}
				l.license, err = readEntry(f, maxLicense)
				if err != nil {
					return l, err
				}
				l.licenseName = strings.TrimPrefix(f.Name, wrapper+"/")
				break
			}
		}
		if l.licenseName != "" {
			break
		}
	}
	if len(l.license) == 0 {
		return l, errors.New("original upstream license file is missing")
	}
	if !validLicenseText(l.license) {
		return l, errors.New("original upstream license contains unsupported text")
	}
	text := strings.ToLower(string(l.license))
	for _, term := range []string{"non-commercial", "noncommercial", "non commercial", "personal use only", "cc by-nc", "非商业", "非商用", "禁止商用"} {
		if strings.Contains(text, term) {
			l.noncommercial = true
			break
		}
	}
	var total uint64
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, l.prefix) {
			continue
		}
		name := strings.TrimPrefix(f.Name, l.prefix)
		if name == "" {
			continue
		}
		mode := f.Mode()
		if !mode.IsRegular() && !mode.IsDir() {
			return l, errors.New("integration contains a link or special file")
		}
		if strings.EqualFold(name, provenance) || strings.EqualFold(name, pending) || strings.EqualFold(name, ".seenzus-gateway-license") {
			return l, errors.New("reserved package filename")
		}
		if mode.IsDir() {
			continue
		}
		if f.UncompressedSize64 > maxExpanded-total {
			return l, errors.New("expanded integration exceeds size limit")
		}
		total += f.UncompressedSize64
		l.files = append(l.files, f)
	}
	return l, nil
}
func (l zipLayout) extract(ctx context.Context, dest *os.Root) error {
	for _, f := range l.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := strings.TrimPrefix(f.Name, l.prefix)
		if err := dest.MkdirAll(path.Dir(name), 0700); err != nil {
			return err
		}
		out, err := dest.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|f.Mode().Perm()&0100)
		if err != nil {
			return err
		}
		r, err := f.Open()
		if err != nil {
			out.Close()
			return errors.New("invalid ZIP entry")
		}
		n, copyErr := io.Copy(out, io.LimitReader(r, int64(f.UncompressedSize64)+1))
		err = errors.Join(copyErr, r.Close(), out.Close())
		if err != nil || uint64(n) != f.UncompressedSize64 {
			return errors.New("failed to verify extracted file")
		}
	}
	return dest.WriteFile(".seenzus-gateway-license", l.license, 0600)
}
