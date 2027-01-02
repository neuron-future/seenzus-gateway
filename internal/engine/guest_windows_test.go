package engine

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestWSLFlagWatches(t *testing.T) {
	// Closing a watched key signals its event. Use unrelated read-only
	// handles so the test needs no registry writes or WSL installation.
	keys := []string{
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion`,
		`SOFTWARE\Microsoft\Windows NT`,
		`SOFTWARE\Microsoft\Windows`,
	}
	for _, tc := range []struct {
		name           string
		count, trigger int
	}{
		{"stable pair", 2, -1},
		{"stable triple", 3, -1},
		{"first before second", 2, 0},
		{"first before second and third", 3, 0},
		{"second before third", 3, 1},
		{"last", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var watches wslFlagWatches
			defer watches.close()
			for i, path := range keys[:tc.count] {
				k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.NOTIFY)
				if err != nil {
					t.Fatal(err)
				}
				filter := uint32(windows.REG_NOTIFY_CHANGE_LAST_SET)
				if i == 1 {
					filter = windows.REG_NOTIFY_CHANGE_NAME
				}
				if err := watches.watch(k, filter); err != nil {
					k.Close()
					t.Fatal(err)
				}
				if i != tc.trigger {
					defer k.Close()
					continue
				}
				if err := k.Close(); err != nil {
					t.Fatal(err)
				}
				state, err := windows.WaitForSingleObject(watches[len(watches)-1], 1000)
				if err != nil || state != windows.WAIT_OBJECT_0 {
					t.Fatalf("key closure did not signal watch %d: %d, %v", i, state, err)
				}
			}
			err := watches.check()
			if tc.trigger < 0 && err != nil || tc.trigger >= 0 && !errors.Is(err, errWSLFlagsChanged) {
				t.Fatalf("trigger %d after %d registrations: %v", tc.trigger, tc.count, err)
			}
			if len(watches) != tc.count {
				t.Fatalf("got %d events for %d registrations", len(watches), tc.count)
			}
			for i, event := range watches {
				state, err := windows.WaitForSingleObject(event, 0)
				want := uint32(windows.WAIT_TIMEOUT)
				if i == tc.trigger {
					want = windows.WAIT_OBJECT_0
				}
				if err != nil || state != want {
					t.Fatalf("watch %d after all registrations: got %d, %v; want %d", i, state, err, want)
				}
			}
		})
	}
	if err := (wslFlagWatches{0}).check(); !errors.Is(err, errWSLFlagsChanged) {
		t.Fatal("failed wait accepted", err)
	}
}
