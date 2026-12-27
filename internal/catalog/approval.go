package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var changedTree = config.NewError(4, "pending_integrity_failed", "The pending directory or its files differ from the approved package. Restore the approved contents or use the documented offline recovery procedure.")
var needsPackage = config.NewError(4, "pending_package_required", "Legacy pending installation requires the matching trusted catalog pin and private/community-<domain>.zip. See docs/COMMUNITY.md.")

// The control-plane receipt is outside the engine mount. Its tree includes
// the original provenance bytes, license copy and empty activation marker.
type approval struct {
	Directory string
	Tree      string
}

func receiptName(domain string) string { return "community-" + domain + ".json" }

func directoryIdentity(dir *os.Root) (string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	id, _, err := fileIdentity(f)
	return id, err
}

// A slash-terminated key denotes a directory. JSON sorts map keys and escapes
// filenames. Each regular file contributes the SHA-256 of its exact bytes.
type fileTree map[string]string

const maxTreeEntries = 60000 // ZIP files plus their implicit parents and metadata
const maxTreePath = 4096

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (tree fileTree) digest() string {
	b, _ := json.Marshal(tree)
	return hashBytes(b)
}

func (tree fileTree) addFile(name string, src io.Reader, size int64) error {
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(src, size+1)); err != nil || n != size {
		return changedTree
	}
	tree[name] = hex.EncodeToString(h.Sum(nil))
	return nil
}

// Derive the expected tree from the checked ZIP, never from a scan of the
// potentially modified destination. Extraction creates only parent directories.
func (layout zipLayout) approval(ctx context.Context, dir *os.Root, record []byte) (approval, error) {
	id, err := directoryIdentity(dir)
	if err != nil {
		return approval{}, err
	}
	tree := fileTree{provenance: hashBytes(record), pending: hashBytes(nil), ".seenzus-gateway-license": hashBytes(layout.license)}
	for _, f := range layout.files {
		if err := ctx.Err(); err != nil {
			return approval{}, err
		}
		name := strings.TrimPrefix(f.Name, layout.prefix)
		if len(name) > maxTreePath {
			return approval{}, changedTree
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			tree[parent+"/"] = ""
		}
		if len(tree) >= maxTreeEntries {
			return approval{}, changedTree
		}
		r, err := f.Open()
		if err != nil {
			return approval{}, changedTree
		}
		err = tree.addFile(name, r, int64(f.UncompressedSize64))
		if errors.Join(err, r.Close()) != nil {
			return approval{}, changedTree
		}
	}
	return approval{Directory: id, Tree: tree.digest()}, nil
}

func (tree fileTree) scan(ctx context.Context, dir *os.Root, prefix string, left *int64) error {
	index, err := dir.Open(".")
	if err != nil {
		return changedTree
	}
	entries, err := index.ReadDir(maxTreeEntries + 1 - len(tree))
	_, end := index.ReadDir(1)
	index.Close()
	if (err != nil && !errors.Is(err, io.EOF)) || !errors.Is(end, io.EOF) || len(tree)+len(entries) > maxTreeEntries {
		return changedTree
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		rel := prefix + name
		st, err := dir.Lstat(name)
		if err != nil || !fs.ValidPath(rel) || len(tree) >= maxTreeEntries || len(rel) > maxTreePath {
			return changedTree
		}
		if st.IsDir() {
			sub, err := openDir(dir, name)
			if err != nil {
				return changedTree
			}
			tree[rel+"/"] = ""
			err = tree.scan(ctx, sub, rel+"/", left)
			sub.Close()
			if err != nil {
				return err
			}
			continue
		}
		if !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > *left {
			return changedTree
		}
		*left -= st.Size()
		f, err := dir.Open(name)
		if err != nil {
			return changedTree
		}
		held, statErr := f.Stat()
		_, links, idErr := fileIdentity(f)
		if statErr != nil || idErr != nil || links != 1 || !os.SameFile(st, held) || !held.Mode().IsRegular() {
			f.Close()
			return changedTree
		}
		err = tree.addFile(rel, f, st.Size())
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (a approval) verify(ctx context.Context, dir *os.Root, recordSHA string) error {
	return a.verifyTree(ctx, dir, recordSHA, false)
}

func (a approval) verifyActive(ctx context.Context, dir *os.Root, recordSHA string) error {
	return a.verifyTree(ctx, dir, recordSHA, true)
}

func (a approval) verifyTree(ctx context.Context, dir *os.Root, recordSHA string, active bool) error {
	id, err := directoryIdentity(dir)
	if err != nil || id != a.Directory {
		return changedTree
	}
	left := int64(maxExpanded) + maxLicense + (2 << 20)
	tree := fileTree{}
	if err := tree.scan(ctx, dir, "", &left); err != nil {
		return err
	}
	if active {
		// Successful activation consumes exactly this empty marker.
		if _, exists := tree[pending]; exists {
			return changedTree
		}
		tree[pending] = hashBytes(nil)
	}
	if tree[provenance] != recordSHA || tree.digest() != a.Tree {
		return changedTree
	}
	return nil
}

func (c *Catalog) approvalDir() (*os.Root, error) {
	base, err := os.OpenRoot(c.root)
	if err != nil {
		return nil, invalidPending
	}
	defer base.Close()
	private, err := openDir(base, "private")
	if errors.Is(err, os.ErrNotExist) {
		return nil, needsPackage
	}
	if err != nil {
		return nil, invalidPending
	}
	return private, nil
}

func readReceipt(private *os.Root, domain string) (approval, error) {
	name := receiptName(domain)
	if _, err := regular(private, name); errors.Is(err, os.ErrNotExist) {
		return approval{}, os.ErrNotExist
	}
	b, err := readLocalFile(private, name, 4096)
	var a approval
	if err != nil || json.Unmarshal(b, &a) != nil || !digestPattern.MatchString(a.Tree) || a.Directory == "" {
		return approval{}, changedTree
	}
	return a, nil
}

func readLegacyArchive(private *os.Root, domain, pin string) ([]byte, error) {
	data, err := readLocalFile(private, "community-"+domain+".zip", maxDownload)
	if err != nil {
		return nil, needsPackage
	}
	if hashBytes(data) != pin {
		return nil, changedTree
	}
	return data, nil
}

// Reopen the original evidence. A missing receipt must never switch a new
// installation to legacy recovery. Only the latter uses the pinned ZIP.
func (c *Catalog) recheckApproval(p Plan, expected approval) error {
	private, err := c.approvalDir()
	if err != nil {
		return changedTree
	}
	defer private.Close()
	current, err := readReceipt(private, p.Domain)
	if p.DownloadSource == "offline" {
		if !errors.Is(err, os.ErrNotExist) {
			return changedTree
		}
		_, err = readLegacyArchive(private, p.Domain, p.ArchiveSHA256)
	} else if current != expected {
		return changedTree
	}
	if err != nil {
		return changedTree
	}
	return nil
}

// A legacy record carries no independent evidence of the extracted bytes.
// Require an administrator-supplied archive and a pin for the very same
// repository, domain and commit. No network lookup or replacement install.
func (c *Catalog) pendingApproval(ctx context.Context, dir *os.Root, p *Plan, entry Integration) (approval, error) {
	private, err := c.approvalDir()
	if err != nil {
		return approval{}, err
	}
	defer private.Close()
	if a, err := readReceipt(private, p.Domain); !errors.Is(err, os.ErrNotExist) {
		return a, err
	}
	if availability.TrialRequested() && p.Domain == availability.TrialDomain {
		// A legacy ZIP cannot attest to the trial license confirmation.
		return approval{}, changedTree
	}
	if entry.Repository != p.Repository || entry.Version != p.Commit || entry.ArchiveSHA256 == "" {
		return approval{}, needsPackage
	}
	data, err := readLegacyArchive(private, p.Domain, entry.ArchiveSHA256)
	if err != nil {
		return approval{}, err
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return approval{}, changedTree
	}
	layout, err := inspectZIP(z, p.Domain, p.Commit)
	if err != nil || string(layout.license) != p.LicenseText || p.LicenseURL != p.Repository+"/blob/"+p.Commit+"/"+layout.licenseName {
		return approval{}, changedTree
	}
	record, err := readLocalFile(dir, provenance, 2<<20)
	if err != nil {
		return approval{}, invalidPending
	}
	p.ArchiveSHA256 = entry.ArchiveSHA256
	p.DownloadSource = "offline"
	p.Integrity = "catalog"
	p.ConfigFlow = layout.configFlow
	p.Noncommercial = p.Noncommercial || entry.Noncommercial || layout.noncommercial
	if p.Noncommercial {
		p.Notice = NoncommercialNotice
	}
	return layout.approval(ctx, dir, record)
}
