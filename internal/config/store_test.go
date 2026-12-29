package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestTargetLifecycleAndPrivateStore(t *testing.T) {
	root := t.TempDir()
	settings := Settings{Listen: "127.0.0.1:9792", EnginePort: 8123, BrokerPort: 1883}
	if err := Init(root, settings); err != nil {
		t.Fatal(err)
	}
	var before Auth
	if err := ReadPrivate(root, "daemon.json", &before); err != nil || len(before.Admin) != 64 || before.Admin == before.Read {
		t.Fatal("invalid credential pair")
	}
	var wg sync.WaitGroup
	for _, name := range []string{"one", "two", "three", "four"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ChangeTarget(root, "add", name, "https://example.invalid", before.Read); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	targets, err := LoadTargets(root)
	if err != nil || len(targets.Entries) != 4 {
		t.Fatal("lost an update")
	}
	if err = ChangeTarget(root, "use", "one", "", ""); err != nil {
		t.Fatal(err)
	}
	file, err := targetFile("one", targets.Entries["one"])
	if err != nil || file == "target-one.json" {
		t.Fatal("missing opaque credential identifier")
	}
	if err := ChangeTarget(root, "add", "ONE", "https://second.invalid", "another"); err == nil {
		t.Fatal("accepted ambiguous case variant")
	}
	other := targets.Entries["two"]
	other.URL = "https://second.invalid"
	targets.Entries["two"] = other
	if _, err := TargetToken(root, "two", targets); err == nil {
		t.Fatal("credential address was not checked")
	}
	legacy := Targets{Entries: map[string]Target{"room": {URL: "https://first.invalid"}, "ROOM": {URL: "https://second.invalid"}}}
	if err := WritePrivate(root, "target-room.json", targetCredential{Token: "legacy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := TargetToken(root, "room", legacy); err == nil {
		t.Fatal("ambiguous legacy credential was returned")
	}
	if err = ChangeTarget(root, "remove", "one", "", ""); err != nil {
		t.Fatal(err)
	}
	targets, _ = LoadTargets(root)
	if targets.Active != "local" {
		t.Fatal("active target not reset")
	}
	if _, err = os.Stat(filepath.Join(root, "private", file)); !os.IsNotExist(err) {
		t.Fatal("removed target credential survived")
	}
	if err = Init(root, settings); err != nil {
		t.Fatal(err)
	}
	var after Auth
	if err = ReadPrivate(root, "daemon.json", &after); err != nil || before != after {
		t.Fatal("repeat init replaced credentials")
	}
	if err = WritePrivate(root, "../outside", map[string]string{}); err == nil {
		t.Fatal("invalid secret path accepted")
	}
}

func TestInitRejectsUnrelatedDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Init(root, Settings{}); err == nil {
		t.Fatal("initialized an unrelated configuration")
	}
	if _, err := os.Stat(filepath.Join(root, "private")); !os.IsNotExist(err) {
		t.Fatal("modified unrelated directory")
	}
	for _, s := range []string{"http://example.org", "https://test:unsafe@example.org", "https://example.org/?credential=no", "https://example.org/api"} {
		if ValidateURL(s) == nil {
			t.Fatal("unsafe gateway address")
		}
	}
	for _, s := range []string{"http://127.0.0.1:9792", "https://example.org", "http://[::1]:9792"} {
		if ValidateURL(s) != nil {
			t.Fatal("valid URL refused")
		}
	}
}

func TestInterruptedLegacyTargetRemovalRevokesBeforePublishing(t *testing.T) {
	root := t.TempDir()
	full := Targets{Active: "Room", Entries: map[string]Target{"Room": {URL: "https://first.invalid"}, "ROOM": {URL: "https://second.invalid"}}}
	list := filepath.Join(root, "targets.json")
	if err := atomicJSON(list, full); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"Room", "ROOM"} {
		if err := WritePrivate(root, "target-"+key+".json", targetCredential{Token: "legacy-fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	stale := Targets{Entries: map[string]Target{"ROOM": full.Entries["ROOM"]}}
	if tok, err := TargetToken(root, "ROOM", stale); err == nil || tok != "" {
		t.Fatal("stale view hid a live collision")
	}
	interrupted := errors.New("simulated interruption before publishing target list")
	err := changeTarget(root, "remove", "Room", "", "", func(next Targets) error {
		if next.Entries["ROOM"].ID == "" {
			t.Fatal("survivor kept its legacy lookup")
		}
		for _, key := range []string{"Room", "ROOM"} {
			if _, e := os.Stat(filepath.Join(root, "private", "target-"+key+".json")); !os.IsNotExist(e) {
				t.Fatal("legacy file still exists before index write")
			}
		}
		return interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal("did not reach the index publication boundary")
	}
	unchanged, err := LoadTargets(root)
	if err != nil || len(unchanged.Entries) != 2 || unchanged.Active != "Room" {
		t.Fatal("failed update published the new list")
	}
	if tok, err := TargetToken(root, "ROOM", stale); err == nil || tok != "" {
		t.Fatal("interrupted removal exposed a token")
	}
	if err = ChangeTarget(root, "remove", "Room", "", ""); err != nil {
		t.Fatal(err)
	}
	now, err := LoadTargets(root)
	if err != nil || len(now.Entries) != 1 || now.Entries["ROOM"].ID == "" || now.Active != "local" {
		t.Fatal("retry did not detach the surviving target")
	}
	if err = WritePrivate(root, "target-ROOM.json", targetCredential{Token: "orphan-fixture"}); err != nil {
		t.Fatal(err)
	}
	for _, view := range []Targets{stale, now} {
		if tok, err := TargetToken(root, "ROOM", view); err == nil || tok != "" {
			t.Fatal("old credential reached the survivor")
		}
	}
}

func TestManifestOnLoad(t *testing.T) {
	const current = "https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json"
	const mirror = "https://mirror.example.com/ota/stable/ota-manifest.json"
	for input, want := range map[string]string{
		mirror: mirror, current + ".custom": current + ".custom", current: current,
	} {
		root := t.TempDir()
		settings := Settings{Listen: "127.0.0.1:9792", EnginePort: 8123, BrokerPort: 1883,
			Update: UpdateSettings{Enabled: false, AutoDownload: false, AutoApply: true,
				Channel: "beta", CheckIntervalMinutes: 72, DismissedVersion: "1.2.3", ManifestURL: input}}
		path := filepath.Join(root, "config.json")
		if err := atomicJSON(path, settings); err != nil {
			t.Fatal(err)
		}
		got, err := Load(root)
		settings.Update.ManifestURL = want
		if err != nil || got.Update != settings.Update {
			t.Fatalf("loading %q: %+v, %v", input, got.Update, err)
		}
		if err := Update(root, func(s *Settings) { s.Desired = true }); err != nil {
			t.Fatal(err)
		}
		var saved Settings
		if err := load(path, &saved); err != nil || saved.Update != settings.Update {
			t.Fatalf("persisting %q: %+v, %v", input, saved.Update, err)
		}
	}
}

func TestDurablePrivatePublication(t *testing.T) {
	for _, failAt := range []int{0, 1, 2} {
		root := t.TempDir()
		private := filepath.Join(root, "private")
		path := filepath.Join(private, "trial.json")
		fault := errors.New("directory sync failed")
		syncs := 0
		syncDir := func(dir string) error {
			syncs++
			if syncs > 2 || dir != []string{private, root}[syncs-1] {
				t.Fatal("unexpected directory sync", dir)
			}
			var value int
			if err := load(path, &value); err != nil || value != 1 {
				t.Fatal("sync before publication", err)
			}
			if syncs == failAt {
				return fault
			}
			return syncDirectory(dir)
		}
		err := writePrivate(root, "trial.json", 1, syncDir)
		if failAt == 0 && (err != nil || syncs != 2) || failAt != 0 && (!errors.Is(err, fault) || syncs != failAt) {
			t.Fatal("sync failure lost", err, syncs)
		}
		// Retry must still sync the parent even though private/ now exists.
		syncs, failAt = 0, 0
		if err = writePrivate(root, "trial.json", 1, syncDir); err != nil || syncs != 2 {
			t.Fatal("retry", err)
		}
	}
}

func TestFileSyncFailureBeforeReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	if err := atomicJSON(path, 1); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("file sync failed")
	err := atomicJSONWithBarriers(path, 2, func(f *os.File) error {
		if stat, e := f.Stat(); e != nil || stat.Size() == 0 {
			t.Fatal("sync must follow the write")
		}
		return fault
	}, func(string) error { t.Fatal("published after sync failure"); return nil })
	var got int
	if !errors.Is(err, fault) || load(path, &got) != nil || got != 1 {
		t.Fatal("lost previous record after temp sync failure")
	}
}

func TestSettingsReplaceSyncError(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	if err := atomicJSON(path, 1); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("directory sync failed")
	err := atomicJSONWithSync(path, 2, func(dir string) error {
		var value int
		if dir != root || load(path, &value) != nil || value != 2 {
			t.Fatal("directory sync did not follow replacement")
		}
		return fault
	})
	if !errors.Is(err, fault) {
		t.Fatal("directory failure ignored", err)
	}
}

func TestPlatformPublication(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "absent")
	// Windows requests write-through on replacement and does not try to
	// FlushFileBuffers on a directory. Unix must report directory open errors.
	if err := syncDirectory(missing); (err == nil) != (runtime.GOOS == "windows") {
		t.Fatal("unexpected directory sync behavior", err)
	}
	if err := syncDirectory(root); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "existing.json")
	if err := atomicJSON(dest, 1); err != nil {
		t.Fatal(err)
	}
	var rename *os.LinkError
	if err := replaceJSON(missing, dest); !errors.As(err, &rename) || rename.Op != "rename" || rename.Old != missing || rename.New != dest {
		t.Fatal("lost rename error contract", err)
	}
	var n int
	if err := load(dest, &n); err != nil || n != 1 {
		t.Fatal("replacement destroyed old data", err)
	}
}

func TestR3DaemonInitialization(t *testing.T) {
	root := t.TempDir()
	cfg := Settings{InstallID: "seenzus-gateway-reserved", Initializing: true, DaemonInitID: "wrong", Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883, Update: DefaultUpdate()}
	publish := func() {
		if err := atomicJSON(filepath.Join(root, "config.json"), cfg); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	if Init(root, Settings{}) == nil {
		t.Fatal("foreign reservation accepted")
	}
	cfg.DaemonInitID = cfg.InstallID
	publish()
	if InitInstall(root, Settings{}, cfg.InstallID) == nil {
		t.Fatal("installer adopted daemon transaction")
	}
	if err := Init(root, Settings{}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "private", "daemon.json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// A second interruption after publishing authority must not rotate it.
	publish()
	if err = Init(root, Settings{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("authority replaced", err)
	}
	got, err := Load(root)
	if err != nil || got.Initializing || got.DaemonInitID != "" || got.InstallID != cfg.InstallID {
		t.Fatal("incomplete reservation", err)
	}
	if err = os.Rename(path, path+".fixture"); err != nil {
		t.Fatal(err)
	}
	if Init(root, Settings{}) == nil {
		t.Fatal("completed gateway re-keyed")
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("replacement published")
	}
}
