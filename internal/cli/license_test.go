package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestInstallUsesReviewedCommitAndLicense(t *testing.T) {
	const commit = "0123456789012345678901234567890123456789"
	const license = "personal-use terms"
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a map[string]any
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/integration/install" || r.Header.Get("Authorization") != "Bearer test-bearer" {
			t.Error("incorrect route or credential")
		}
		result := control.Envelope{OK: true}
		if control.Bool(a, "dry_run") {
			result.Data = map[string]string{"commit": commit, "license_text": license, "license_url": "https://example.invalid/license", "license_sha256": "test-digest", "notice": "Non-commercial use", "archive_sha256": "test-archive", "download_source": "mirror-1"}
		} else {
			writes.Add(1)
			if !control.Bool(a, "yes") || a["approved_commit"] != commit || a["approved_license_sha256"] != "test-digest" || a["approved_archive_sha256"] != "test-archive" {
				t.Error("write was not bound to reviewed terms")
			}
		}
		json.NewEncoder(w).Encode(result)
	}))
	defer srv.Close()
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	defaults, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	if err = config.Init(root, defaults); err != nil {
		t.Fatal(err)
	}
	if err = config.ChangeTarget(root, "add", "test", srv.URL, "test-bearer"); err != nil {
		t.Fatal(err)
	}
	for _, approved := range []bool{false, true} {
		args := []string{"integration", "install", "custom", "--target", "test"}
		if approved {
			args = append(args, "--yes")
		}
		v, err := parse(args, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		_, exit := execute(context.Background(), v, strings.NewReader(""), &stderr, false)
		if !strings.Contains(stderr.String(), license) || !strings.Contains(stderr.String(), "example.invalid/license") || !strings.Contains(stderr.String(), "mirror-1") {
			t.Fatal("missing original terms")
		}
		if approved && (exit != 0 || writes.Load() != 1) || !approved && (exit != 3 || writes.Load() != 0) {
			t.Fatal("unexpected consent outcome", exit)
		}
	}
}
