package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLANExportDuringRenewal(t *testing.T) {
	for _, how := range []string{"brief", "held"} {
		t.Run(how, func(t *testing.T) {
			s, _ := entryFixture(t)
			if err := os.WriteFile(filepath.Join(s.root, "web-lan.json"), []byte(`{"listen":"192.168.1.101:9792"}`), 0600); err != nil {
				t.Fatal(err)
			}
			id := &localIdentity{root: s.root, listen: testLAN}
			now := time.Now()
			if err := id.load(now.Add(-90*24*time.Hour + time.Minute)); err != nil {
				t.Fatal(err)
			}
			old, ca := id.pair, id.ca
			path := filepath.Join(s.root, "lan-tls", "identity.json")
			before := lanFile(t, path)
			// Pin the same Windows read handle as an independent lan-ca process.
			reader, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if how == "brief" {
				timer := time.AfterFunc(25*time.Millisecond, func() { reader.Close() })
				defer timer.Stop()
			}
			got, err := id.certificate(now)
			if err != nil {
				t.Fatal("lost a still-valid certificate during export")
			}
			if how == "held" {
				if got != old || !bytes.Equal(before, lanFile(t, path)) {
					t.Fatal("failed replacement changed the serving or persisted identity")
				}
				if !id.retry.Equal(now.Add(time.Second)) {
					t.Fatal("unexpected retry delay for a busy record")
				}
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				got, err = id.certificate(now.Add(time.Second))
			}
			if err != nil || got == old || !id.retry.IsZero() || id.trust().Renewal != "" {
				t.Fatal("reader released but automatic renewal still blocked")
			}
			der, err := LocalLANCA(s.root)
			if err != nil || !bytes.Equal(der, ca.Raw) {
				t.Fatal("export changed CA")
			}
			restart := &localIdentity{root: s.root, listen: testLAN, readOnly: true}
			if restart.load(now.Add(time.Second)) != nil || !restart.pair.Leaf.Equal(got.Leaf) {
				t.Fatal("renewed certificate not persisted")
			}
		})
	}
}
