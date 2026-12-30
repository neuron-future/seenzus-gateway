//go:build !xiaomi_home_trial

package catalog

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestPublicXiaomiHomeApproval(t *testing.T) {
	c := New(t.TempDir())
	t.Setenv("SEENZUS_GATEWAY_COMMUNITY_SOURCES", mirrorBase)
	var requests []string
	c.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.String())
		return response(200, []byte("incorrect digest")), nil
	})
	raw, err := c.Do(t.Context(), "search", map[string]any{"query": "米家"})
	if err != nil || len(raw.([]Integration)) != 1 {
		t.Fatal("standard catalog", err)
	}
	entry := raw.([]Integration)[0]
	if entry.Domain != "xiaomi_home" || !entry.Noncommercial || entry.Repository != "https://github.com/XiaoMi/ha_xiaomi_home" ||
		entry.Version != "75b3acb6325a3a8d295688b13904737d6738a6a5" || entry.ArchiveSHA256 != "8e66cba110aaf729fd58d6aace8d72deda7bd0022da56766f148bb929bf01059" ||
		xiaomiLicense != "a215c70236368e05dd1a6a85aff7a880065c64b041efd1f54366ac9f070b95e4" {
		t.Fatal("untrusted catalog entry", entry)
	}
	plan := Plan{Integration: entry, Commit: entry.Version, LicenseSHA256: xiaomiLicense}
	reject := func(args map[string]any, code string) {
		t.Helper()
		_, err := c.Do(t.Context(), "install", args)
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != code {
			t.Fatalf("want %s, got %v", code, err)
		}
	}
	reject(confirmPending(plan), "invalid_catalog_request") // Unmanaged engine.
	c.Activate = func(Activation) error { t.Fatal("unapproved package activated"); return nil }
	for _, key := range []string{"yes", "approved_commit", "approved_archive_sha256", "approved_license_sha256"} {
		args := confirmPending(plan)
		delete(args, key)
		reject(args, "confirmation_required")
		if key != "yes" {
			args[key] = strings.Repeat("a", 64)
			reject(args, "approval_changed")
		}
	}
	for _, key := range []string{"ref", "version", "commit", "repository", "repo"} {
		args := confirmPending(plan)
		args[key] = "HEAD"
		reject(args, "invalid_catalog_request")
	}
	if len(requests) != 0 {
		t.Fatal("network before approval", requests)
	}
	reject(map[string]any{"id": entry.Domain, "dry_run": true}, "license_failed")
	if len(requests) != 1 || requests[0] != "https://raw.githubusercontent.com/XiaoMi/ha_xiaomi_home/"+entry.Version+"/LICENSE.md" {
		t.Fatal("expected only the pinned license", requests)
	}
	reject(confirmPending(plan), "integrity_failed")
	if len(requests) != 2 || requests[1] != "https://codeload.github.com/XiaoMi/ha_xiaomi_home/zip/"+entry.Version {
		t.Fatal("wrong archive source", requests)
	}
}

func TestXiaomiCatalogCannotOverridePin(t *testing.T) {
	c := New(t.TempDir())
	for _, pin := range []Integration{
		{Repository: fixtureRepo, Version: xiaomiCommit, ArchiveSHA256: xiaomiArchive},
		{Repository: xiaomiRepository, Version: "HEAD"},
		{Repository: xiaomiRepository, Version: xiaomiCommit, ArchiveSHA256: strings.Repeat("a", 64)},
		xiaomiEntry(),
	} {
		row := fmt.Sprintf(`{"integrations":[{"domain":"xiaomi_home","name":"Override","repository":%q,"version":%q,"archive_sha256":%q}]}`, pin.Repository, pin.Version, pin.ArchiveSHA256)
		if err := os.WriteFile(filepath.Join(c.root, "catalog.json"), []byte(row), 0600); err != nil {
			t.Fatal(err)
		}
		items, err := c.community()
		if pin.Domain == "" {
			if err == nil {
				t.Fatal("accepted conflicting pin", pin)
			}
		} else if err != nil || !items[pin.Domain].Noncommercial || items[pin.Domain].Name != pin.Name {
			t.Fatal("operator metadata replaced trusted entry", err)
		}
	}
}
