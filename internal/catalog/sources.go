package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type archiveSource struct {
	base, label string
}

func githubSource() archiveSource { return archiveSource{"https://codeload.github.com", "github"} }

// Only the local catalog can enable mirrors for a commit. A caller-supplied
// approval, a ref advertisement or a checksum served by the mirror cannot.
func archiveSources(pinned bool) ([]archiveSource, error) {
	raw := os.Getenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES")
	if raw == "" {
		raw = "github"
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 4 {
		return nil, invalid("configure at most four community sources")
	}
	var sources []archiveSource
	for i, part := range parts {
		base := strings.TrimSpace(part)
		if base == "github" {
			sources = append(sources, githubSource())
			continue
		}
		if !config.PublicBaseURL(base) {
			return nil, invalid(fmt.Sprintf("invalid community source %d: expected github or a public HTTPS base", i+1))
		}
		if pinned {
			base = strings.TrimSuffix(base, "/")
			hash := sha256.Sum256([]byte(base))
			sources = append(sources, archiveSource{base, fmt.Sprintf("mirror-%d-%x", i+1, hash[:6])})
		}
	}
	if len(sources) == 0 {
		return nil, invalid("mirror-only installation requires a trusted catalog commit and archive_sha256")
	}
	return sources, nil
}

// Retry availability failures only. Once a source returns a body, no other
// source may mask a format, size or integrity failure.
func (c *Catalog) fetchArchive(ctx context.Context, sources []archiveSource, repo string, plan *Plan, tmp *os.File, approved string) (int64, error) {
	var failures []string
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		r, err := c.get(ctx, src.base+"/"+repo+"/zip/"+plan.Commit)
		if err != nil {
			failures = append(failures, src.label+": "+err.Error())
			continue
		}
		if status := r.StatusCode; status != http.StatusOK {
			r.Body.Close()
			failures = append(failures, fmt.Sprintf("%s: HTTP %d", src.label, status))
			if status == 404 || status == 408 || status == 429 || status >= 500 {
				continue
			}
			break
		}
		defer r.Body.Close()
		plan.DownloadSource = src.label
		if r.ContentLength > maxDownload || strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "html") {
			return 0, config.NewError(4, "archive_invalid", src.label+": oversized or HTML response")
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, maxDownload+1))
		if err != nil || n > maxDownload {
			return 0, config.NewError(4, "archive_invalid", src.label+": incomplete or oversized ZIP")
		}
		digest := hex.EncodeToString(h.Sum(nil))
		plan.Integrity = "github-preview"
		if plan.ArchiveSHA256 != "" {
			plan.Integrity = "catalog"
			if digest != plan.ArchiveSHA256 {
				return 0, config.NewError(4, "integrity_failed", src.label+": archive SHA-256 differs from trusted catalog")
			}
		}
		if !plan.DryRun && approved != digest {
			return 0, config.NewError(3, "approval_changed", src.label+": archive SHA-256 differs from preview")
		}
		plan.ArchiveSHA256 = digest
		return n, nil
	}
	return 0, config.NewError(4, "download_failed", strings.Join(failures, ", "))
}
