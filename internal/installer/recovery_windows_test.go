package installer

import (
	"errors"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
	"testing"
)

func TestR2MissingSCMRegistration(t *testing.T) {
	for _, tc := range []struct {
		openErr error
		create  bool
	}{
		{windows.ERROR_SERVICE_DOES_NOT_EXIST, true}, {windows.ERROR_ACCESS_DENIED, false}, {nil, false},
	} {
		created := false
		s := &mgr.Service{}
		got, newService, err := acquireService(true, func() (*mgr.Service, error) {
			if tc.openErr != nil {
				return nil, tc.openErr
			}
			return s, nil
		}, func() (*mgr.Service, error) { created = true; return s, nil })
		if created != tc.create || newService != created {
			t.Fatal("unexpected SCM creation")
		}
		if tc.openErr == windows.ERROR_ACCESS_DENIED {
			if !errors.Is(err, tc.openErr) || got != nil {
				t.Fatal("SCM error hidden")
			}
		} else if got != s || err != nil {
			t.Fatal("SCM resume failed", err)
		}
	}
}
