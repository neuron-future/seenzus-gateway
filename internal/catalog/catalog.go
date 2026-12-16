// Package catalog searches the release's engine manifests and installs
// explicitly selected community integrations into a local gateway.
package catalog

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

//go:embed builtins.json
var builtinJSON []byte

type Integration struct {
	Domain            string   `json:"domain"`
	Name              string   `json:"name"`
	Source            string   `json:"source"`
	Repository        string   `json:"repository,omitempty"`
	Version           string   `json:"version,omitempty"`
	License           string   `json:"license,omitempty"`
	Noncommercial     bool     `json:"noncommercial,omitempty"`
	CompanionServices []string `json:"companion_services,omitempty"`
}

var domainPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var repoPart = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,99}$`)
var versionPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,127}$`)
var commitPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

var builtins = sync.OnceValue(func() map[string]Integration {
	var pairs [][2]string
	if err := json.Unmarshal(builtinJSON, &pairs); err != nil {
		panic("invalid built-in search index")
	}
	items := make(map[string]Integration, len(pairs))
	for _, pair := range pairs {
		items[pair[0]] = Integration{Domain: pair[0], Name: pair[1], Source: "builtin"}
	}
	return items
})

type Catalog struct {
	// Activate runs after atomic publication for a running, managed engine.
	Activate func() error
	root     string
	client   *http.Client
	mu       sync.Mutex
}

func New(root string) *Catalog {
	return &Catalog{root: root, client: &http.Client{
		Timeout:       90 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Catalog) Do(ctx context.Context, action string, args map[string]any) (any, error) {
	community, err := c.community()
	if err != nil {
		return nil, err
	}
	switch action {
	case "search":
		result := []Integration{}
		query := strings.ToLower(strings.TrimSpace(arg(args, "query")))
		hidden := availability.HiddenDomains(c.root)
		for _, items := range []map[string]Integration{builtins(), community} {
			for _, entry := range items {
				if strings.Contains(strings.ToLower(entry.Domain+" "+entry.Name), query) && !hidden[entry.Domain] {
					entry.CompanionServices = service.ForIntegration(entry.Domain)
					result = append(result, entry)
				}
			}
		}
		if len(result) == 0 {
			if err := availability.Search(c.root, query); err != nil {
				return nil, err
			}
		}
		sort.Slice(result, func(i, j int) bool {
			if query != "" && (result[i].Domain == query) != (result[j].Domain == query) {
				return result[i].Domain == query
			}
			return result[i].Domain < result[j].Domain
		})
		if n, has := args["limit"]; has {
			var limit int
			switch v := n.(type) {
			case float64:
				if v != float64(int(v)) {
					return nil, invalid("limit must be an integer")
				}
				limit = int(v)
			case int:
				limit = v
			default:
				return nil, invalid("limit must be an integer")
			}
			if limit < 0 {
				return nil, invalid("limit must be nonnegative")
			}
			if limit < len(result) {
				result = result[:limit]
			}
		}
		return result, nil
	case "install":
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.install(ctx, community, args)
	default:
		return nil, invalid("unknown catalog action")
	}
}

func invalid(message string) error { return config.NewError(2, "invalid_catalog_request", message) }
func arg(args map[string]any, names ...string) string {
	for _, name := range names {
		if v, ok := args[name].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func repository(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return "", invalid("provide a public HTTPS GitHub repository URL")
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
	if len(parts) != 2 || !repoPart.MatchString(parts[0]) || !repoPart.MatchString(parts[1]) {
		return "", invalid("provide a GitHub owner and repository")
	}
	parts[1] = strings.TrimSuffix(parts[1], ".git")
	if !repoPart.MatchString(parts[1]) {
		return "", invalid("invalid repository name")
	}
	return strings.Join(parts, "/"), nil
}

func validVersion(s string) bool {
	return versionPattern.MatchString(s) && !strings.Contains(s, "..") && !strings.Contains(s, "//") && !strings.HasSuffix(s, "/")
}

func (c *Catalog) community() (map[string]Integration, error) {
	items := map[string]Integration{
		"xiaomi_home": {Domain: "xiaomi_home", Name: "Xiaomi Home", Source: "community", Repository: "https://github.com/XiaoMi/ha_xiaomi_home", Version: "HEAD", License: "Upstream Xiaomi license", Noncommercial: true},
	}
	f, err := os.Open(filepath.Join(c.root, "catalog.json"))
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, errors.New("cannot read community catalog")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 2<<20+1))
	if err != nil || len(b) > 2<<20 {
		return nil, errors.New("community catalog exceeds size limit")
	}
	var index struct {
		Integrations []Integration `json:"integrations"`
	}
	if json.Unmarshal(b, &index) != nil || index.Integrations == nil {
		return nil, errors.New("invalid community catalog")
	}
	for _, item := range index.Integrations {
		repo, err := repository(item.Repository)
		if err != nil || !domainPattern.MatchString(item.Domain) || !validVersion(item.Version) || len(item.License) > 128 || len(item.Name) > 200 {
			return nil, errors.New("invalid community catalog entry")
		}
		if _, builtin := builtins()[item.Domain]; builtin || item.Domain == "seenzus_bridge" {
			return nil, errors.New("community entry conflicts with a reserved domain")
		}
		item.Source = "community"
		item.Repository = "https://github.com/" + repo
		if item.Name == "" {
			item.Name = item.Domain
		}
		if item.Domain == "xiaomi_home" {
			item.Noncommercial = true
		}
		items[item.Domain] = item
	}
	return items, nil
}

type Plan struct {
	Integration
	Commit        string `json:"commit,omitempty"`
	LicenseURL    string `json:"license_url"`
	LicenseText   string `json:"license_text"`
	LicenseSHA256 string `json:"license_sha256"`
	Notice        string `json:"notice"`
	DryRun        bool   `json:"dry_run,omitempty"`
	Installed     bool   `json:"installed,omitempty"`
}

func (c *Catalog) install(ctx context.Context, community map[string]Integration, args map[string]any) (any, error) {
	domain := arg(args, "domain", "id")
	if !domainPattern.MatchString(domain) || domain == "seenzus_bridge" {
		return nil, invalid("choose an installable integration domain")
	}
	if err := availability.Check(c.root, domain); err != nil {
		return nil, err
	}
	if _, ok := builtins()[domain]; ok {
		return nil, invalid("this integration is already built into the engine")
	}
	entry, found := community[domain]
	if !found {
		entry = Integration{Domain: domain, Name: domain, Source: "community"}
	}
	if repo := arg(args, "repository", "repo"); repo != "" && repo != entry.Repository {
		entry.Repository = repo
		entry.Version = ""
		entry.License = "Upstream repository license"
	}
	ref := arg(args, "ref", "version", "commit")
	if ref != "" {
		entry.Version = ref
	}
	repo, err := repository(entry.Repository)
	if err != nil {
		return nil, err
	}
	entry.Repository = "https://github.com/" + repo
	dry, _ := args["dry_run"].(bool)
	dir, pendingPlan, err := localInstall(c.root, domain)
	if err != nil {
		return nil, err
	}
	if pendingPlan != nil {
		defer dir.Close()
		plan := *pendingPlan
		if plan.Repository != entry.Repository {
			return nil, invalidPending
		}
		for _, key := range []string{"ref", "version", "commit"} {
			if value, supplied := args[key]; supplied && value != "" && value != plan.Commit {
				return nil, config.NewError(3, "approval_changed", "Finish activating the previously approved commit before selecting a different ref.")
			}
		}
		plan.DryRun, plan.Installed = dry, !dry
		if dry {
			return plan, nil
		}
		if args["yes"] != true {
			return nil, config.NewError(3, "confirmation_required", "Review and confirm the pending installation.")
		}
		if arg(args, "approved_commit") != plan.Commit || arg(args, "approved_license_sha256") != plan.LicenseSHA256 {
			return nil, config.NewError(3, "approval_changed", "The approval does not match the pending installation.")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return c.activate(dir, plan)
	}
	if dir != nil {
		dir.Close()
	}
	if !validVersion(entry.Version) {
		return nil, invalid("supply a tag, ref or full commit for this repository")
	}
	if yes, _ := args["yes"].(bool); !dry && (!yes || arg(args, "approved_commit") == "" || arg(args, "approved_license_sha256") == "") {
		return nil, config.NewError(3, "confirmation_required", "Preview the pinned upstream license, then confirm its commit and license digest.")
	}
	commit, err := c.resolve(ctx, repo, entry.Version)
	if err != nil {
		return nil, err
	}
	if !dry && arg(args, "approved_commit") != commit {
		return nil, config.NewError(3, "approval_changed", "The upstream commit changed. Review the updated license before installation.")
	}
	plan := Plan{Integration: entry, DryRun: dry, Commit: commit}
	return c.download(ctx, repo, commit, plan, arg(args, "approved_license_sha256"))
}

func (c *Catalog) get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.New("invalid upstream location")
	}
	req.Header.Set("User-Agent", "seenzus-gateway")
	res, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach the public integration repository")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, errors.New("upstream repository or version unavailable")
	}
	return res.Body, nil
}
func (c *Catalog) resolve(ctx context.Context, repo, ref string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !repoPart.MatchString(owner) || !repoPart.MatchString(name) || !validVersion(ref) {
		return "", invalid("invalid repository or ref")
	}
	if commitPattern.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	r, err := c.get(ctx, "https://github.com/"+repo+".git/info/refs?service=git-upload-pack")
	if err != nil {
		return "", err
	}
	defer r.Close()
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(data) > limit {
		return "", errors.New("invalid or oversized upstream refs")
	}
	return advertisedCommit(data, ref)
}

// Git Smart HTTP v0. A flush separates the service announcement from
// the refs. Validate through the final flush even if HEAD matched first.
func advertisedCommit(data []byte, ref string) (string, error) {
	bad := errors.New("invalid git ref advertisement")
	data, ok := bytes.CutPrefix(data, []byte("001e# service=git-upload-pack\n0000"))
	if !ok {
		return "", bad
	}
	refs := make(map[string]string)
	var target string
	for !bytes.Equal(data, []byte("0000")) {
		var size [2]byte
		if len(data) < 4 {
			return "", bad
		}
		if _, err := hex.Decode(size[:], data[:4]); err != nil {
			return "", bad
		}
		n := int(size[0])<<8 | int(size[1])
		if n < 5 || n > 65520 || n > len(data) {
			return "", bad
		}
		line := strings.TrimSuffix(string(data[4:n]), "\n")
		data = data[n:]
		if strings.ContainsAny(line, "\r\n") {
			return "", bad
		}
		record, caps, hasCaps := strings.Cut(line, "\x00")
		if hasCaps {
			if len(refs) != 0 || strings.ContainsRune(caps, 0) {
				return "", bad
			}
			for _, cap := range strings.Fields(caps) {
				if branch, found := strings.CutPrefix(cap, "symref=HEAD:"); found {
					if target != "" || !strings.HasPrefix(branch, "refs/heads/") {
						return "", bad
					}
					target = branch
				}
			}
		}
		sha, name, _ := strings.Cut(record, " ")
		if !commitPattern.MatchString(sha) || sha == strings.Repeat("0", 40) ||
			(name != "HEAD" && !strings.HasPrefix(name, "refs/")) ||
			strings.ContainsAny(name, " \t") || refs[name] != "" {
			return "", bad
		}
		refs[name] = strings.ToLower(sha)
	}
	if ref == "HEAD" {
		if target != "" {
			if refs["HEAD"] != "" && refs["HEAD"] != refs[target] {
				return "", bad
			}
			ref = target
		}
	} else if !strings.HasPrefix(ref, "refs/") {
		if refs["refs/heads/"+ref] != "" {
			ref = "refs/heads/" + ref
		} else {
			ref = "refs/tags/" + ref
		}
	}
	if refs[ref] == "" {
		return "", errors.New("upstream ref not found")
	}
	if strings.HasPrefix(ref, "refs/tags/") && refs[ref+"^{}"] != "" {
		return refs[ref+"^{}"], nil
	}
	return refs[ref], nil
}
