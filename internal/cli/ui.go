package cli

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/control"
)

var ticketFragment = regexp.MustCompile("^#ticket=[a-f0-9]{64}$")
var errLaunchPending = errors.New("browser launcher still running")

func dashboardLink(ctx context.Context, ep endpoint, v invocation, open func(string) error) (control.Envelope, int) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	res, n := ep.request(ctx, v.cmd, map[string]any{}, v.readOnly)
	if n != 0 {
		// Do not echo a server-supplied error body, which could include a ticket.
		if n == 3 {
			return control.Failure(3, "ui_authorization", "A gateway operator credential is required to get a dashboard link.")
		}
		return control.Failure(n, "ui_unavailable", "The dashboard link is unavailable. Check the target and daemon.")
	}
	base := strings.TrimSuffix(ep.url, "/") + "/"
	fields, _ := res.Data.(map[string]any)
	link := control.Str(fields, "url")
	if link != base && (!strings.HasPrefix(link, base) || !ticketFragment.MatchString(strings.TrimPrefix(link, base))) {
		return control.Failure(4, "invalid_link", "The gateway returned an invalid dashboard link.")
	}
	if v.openUI {
		if e := open(link); e != nil {
			if errors.Is(e, errLaunchPending) {
				return control.Result(map[string]any{"status": "launch_pending", "url": base, "next": "If the dashboard does not open, run seenzus-gateway ui to print a new link."}, nil)
			}
			return control.Failure(4, "browser_open", "The browser could not be opened. Run seenzus-gateway ui to print a link.")
		}
		return control.Result(map[string]any{"opened": true, "url": base}, nil)
	}
	return control.Result(map[string]string{"url": link}, nil)
}
