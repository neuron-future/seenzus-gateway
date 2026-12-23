package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestWindowsCacheImport(t *testing.T) {
	version := path.Dir(config.LegacyUVLock)
	for _, tc := range []struct {
		name  string
		entry tar.Header
		ok    bool
	}{
		{"empty-lock", tar.Header{Name: config.LegacyUVLock, Typeflag: tar.TypeReg, Mode: 0666}, true},
		{"symlink", tar.Header{Name: version + "/link", Typeflag: tar.TypeSymlink, Linkname: "other"}, false},
		{"hardlink", tar.Header{Name: version + "/link", Typeflag: tar.TypeLink, Linkname: "engine/file"}, false},
		{"traversal", tar.Header{Name: version + "/../escaped", Typeflag: tar.TypeReg}, false},
		{"directory-lock", tar.Header{Name: config.LegacyUVLock, Typeflag: tar.TypeDir, Mode: 0777}, false},
		{"wrong-uid", tar.Header{Name: config.LegacyUVLock, Typeflag: tar.TypeReg, Mode: 0666, Uid: 1}, false},
		{"duplicate", tar.Header{Name: version + "/package.py", Typeflag: tar.TypeReg}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"engine", "engine/deps", version} {
				must(tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0777}))
			}
			must(tw.WriteHeader(&tar.Header{Name: version + "/package.py", Typeflag: tar.TypeReg, Mode: 0666, Size: 1}))
			_, err := tw.Write([]byte("x"))
			must(err)
			must(tw.WriteHeader(&tc.entry))
			must(tw.WriteHeader(&tar.Header{Name: "engine/deps/other", Typeflag: tar.TypeReg, Mode: 0600, Size: 4}))
			_, err = tw.Write([]byte("keep"))
			must(err)
			must(tw.Close())
			must(gz.Close())
			root := t.TempDir()
			err = extract(t.Context(), &buf, root)
			if !tc.ok {
				if err == nil {
					t.Fatal("unsafe cache member accepted")
				}
				return
			}
			must(err)
			wantFile(t, root, "engine/deps/other", "keep")
			if _, err = os.Lstat(filepath.Join(root, version)); !os.IsNotExist(err) {
				t.Fatal("cache survived Windows import")
			}
			for _, name := range []string{"engine", "engine/deps"} {
				st, err := os.Stat(filepath.Join(root, name))
				must(err)
				if st.Mode().Perm() != 0700 {
					t.Fatal("unsafe restored parent")
				}
			}
		})
	}
}
