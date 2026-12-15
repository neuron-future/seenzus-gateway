package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestTemporaryPairingExcludedFromSnapshotAndRestore(t *testing.T) {
	root := t.TempDir()
	temporary := map[string]string{
		"private/seenzus-pairing-" + strings.Repeat("a", 64) + ".json": "synthetic pairing state",
		"private/flow-auth-0Ab_9-z.json":                               "synthetic authorization URL",
		"private/flow-form-" + strings.Repeat("A", 128) + ".json":      "synthetic sensitive form",
	}
	durable := map[string]string{
		"private/seenzus-binding.json":         "binding fixture",
		"private/flows.json":                   "managed entry ownership fixture",
		"private/flow-form-acct.metadata.json": "separate account fixture",
	}
	members := map[string]string{}
	for _, group := range []map[string]string{temporary, durable} {
		for name, body := range group {
			members[name] = body
			sample(t, root, name, body)
		}
	}
	var packed bytes.Buffer
	if err := pack(t.Context(), root, &packed); err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(packed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	for name, marker := range temporary {
		if bytes.Contains(content, []byte(name)) || bytes.Contains(content, []byte(marker)) {
			t.Fatalf("backup retained %s", name)
		}
		wantFile(t, root, name, marker)
	}
	for name, body := range durable {
		if !bytes.Contains(content, []byte(name)) || !bytes.Contains(content, []byte(body)) {
			t.Fatalf("backup omitted %s", name)
		}
	}
	// Simulate an authentic older snapshot that included the then-eligible
	// private file. The remainder of the archive must still restore.
	var legacy bytes.Buffer
	gz := gzip.NewWriter(&legacy)
	tw := tar.NewWriter(gz)
	if err = tw.WriteHeader(&tar.Header{Name: "private", Typeflag: tar.TypeDir, Mode: 0700}); err != nil {
		t.Fatal(err)
	}
	for name, body := range members {
		if err = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(tw, body); err != nil {
			t.Fatal(err)
		}
	}
	if err = tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = gz.Close(); err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if err = extract(t.Context(), &legacy, restored); err != nil {
		t.Fatal(err)
	}
	for name, body := range durable {
		wantFile(t, restored, name, body)
	}
	for name := range temporary {
		if _, err = os.Stat(filepath.Join(restored, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("restored expired session member %s", name)
		}
	}
}

func TestInstallIDRoundTrip(t *testing.T) {
	root := t.TempDir()
	cfg := config.Settings{Listen: "127.0.0.1:9", EnginePort: 1, BrokerPort: 2}
	if e := config.Init(root, cfg); e != nil {
		t.Fatal(e)
	}
	before, e := config.Load(root)
	if e != nil || before.InstallID == "" {
		t.Fatal("missing identity")
	}
	var packed bytes.Buffer
	if e = pack(t.Context(), root, &packed); e != nil {
		t.Fatal(e)
	}
	restored := t.TempDir()
	if e = extract(t.Context(), &packed, restored); e != nil {
		t.Fatal(e)
	}
	if e = config.Init(restored, cfg); e != nil {
		t.Fatal(e)
	}
	after, e := config.Load(restored)
	if e != nil || after.InstallID != before.InstallID {
		t.Fatal("changed gateway identity")
	}
}
