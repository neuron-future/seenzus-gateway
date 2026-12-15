package agentcfg

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClientSavedDuringPublish(t *testing.T) {
	for _, deleting := range []bool{true, false} {
		_, home := sandbox(t)
		path := filepath.Join(home, clients["claude"])
		writeFile(t, path, "original")
		root, err := os.OpenRoot(home)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		op := change{path: clients["claude"], before: []byte("original")}
		if !deleting {
			op.after = []byte("planned")
			writeFile(t, filepath.Join(home, "pending"), string(op.after))
		}
		// Simulate the client saving between the final compare and publication.
		writeFile(t, path, "newer")
		if err = op.publish(root, "pending"); !errors.Is(err, errConflict) {
			t.Fatal("client edit undetected", err)
		}
		if fileText(t, path) != "newer" {
			t.Fatal("overwrote a concurrent edit")
		}
	}
}

func TestClientRenamedAfterFinalRead(t *testing.T) {
	for _, later := range []bool{false, true} {
		_, home := sandbox(t)
		name := clients["claude"]
		path := filepath.Join(home, name)
		writeFile(t, path, "original")
		writeFile(t, filepath.Join(home, "pending"), "planned")
		root, err := os.OpenRoot(home)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		before, err := read(root, name)
		if err != nil {
			t.Fatal(err)
		}
		op := change{path: name, before: before, after: []byte("planned")}
		writeFile(t, filepath.Join(home, "client"), "concurrent")
		if err = root.Rename("client", name); err != nil {
			t.Fatal(err)
		}
		saved, err := atomicReplace(root, "pending", name)
		if err != nil {
			t.Fatal(err)
		}
		if later {
			writeFile(t, path, "newest")
		}
		if err = op.verifyPublished(root, name, saved); !errors.Is(err, errConflict) {
			t.Fatal("did not detect displaced client version", err)
		}
		if later {
			if fileText(t, path) != "newest" || fileText(t, filepath.Join(home, saved)) != "concurrent" {
				t.Fatal("lost one of two client saves")
			}
		} else if fileText(t, path) != "concurrent" {
			t.Fatal("failed to restore concurrent save")
		}
	}
}

func TestLateSaveViaOpenHandle(t *testing.T) {
	_, home := sandbox(t)
	name := clients["claude"]
	path := filepath.Join(home, name)
	writeFile(t, path, "original")
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	writer, err := openEditor(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err = commit(root, []change{{path: name, before: []byte("original"), after: []byte("updated"), backup: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteAt([]byte("lateSave"), 0); err != nil {
		t.Fatal(err)
	}
	if err := writer.Sync(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(path + ".seenzus-gateway-recovery-*")
	if err != nil || len(files) != 1 {
		t.Fatal("missing displaced inode", err)
	}
	if fileText(t, path) != "updated" || fileText(t, path+".bak") != "original" || fileText(t, files[0]) != "lateSave" {
		t.Fatal("lost one of the three independent versions")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(files[0])
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unprotected recovery file")
		}
	}
}

func TestPublishProcessInterruption(t *testing.T) {
	const name = "client.json"
	const staged = "client.json.seenzus-gateway-recovery-pending"
	if mode := os.Getenv("SEENZUS_GATEWAY_TEST_AGENT_INTERRUPT"); mode != "" {
		dir, err := os.OpenRoot(".")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dir.Stat(".seenzus-gateway-agent-interrupt-test"); err != nil {
			t.Fatal(err)
		}
		if err = (change{path: name + ".bak", after: []byte("old")}).apply(dir); err != nil {
			t.Fatal(err)
		}
		if mode == "after" {
			if _, err := atomicReplace(dir, staged, name); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(73) // no defers, no second publication step or cleanup
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"before", "after"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, name)
			writeFile(t, filepath.Join(base, ".seenzus-gateway-agent-interrupt-test"), "fixture")
			writeFile(t, path, "old")
			writeFile(t, filepath.Join(base, staged), "new")
			cmd := exec.Command(exe, "-test.run=^TestPublishProcessInterruption$")
			cmd.Dir = base
			cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_TEST_AGENT_INTERRUPT="+mode)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 73 {
				t.Fatalf("child: %v %s", err, output)
			}
			want := "old"
			if mode == "after" {
				want = "new"
			}
			if fileText(t, path) != want || fileText(t, path+".bak") != "old" {
				t.Fatal("client file or backup lost at interruption")
			}
		})
	}
}
