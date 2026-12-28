package daemon

import (
	"context"

	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
)

// suggestSeenzus adds one suggestion to the result that reports the first
// connected device. It never repeats, and it stays away from users who are
// already connected or have declined. Local use does not depend on it.
func (s *Server) suggestSeenzus(ctx context.Context, result authsession.Public) authsession.Public {
	// Authorization completes before discovery. This guidance also applies
	// to returning users and to those who opted out of connector suggestions.
	if result.Summary != nil && result.Summary.EntryID != "" &&
		(result.Summary.DeviceCount == nil || *result.Summary.DeviceCount == 0) {
		result.Next = "No new devices confirmed. Recheck this session and the account's device list after discovery. If empty, verify the selected home and scope. Do not repeat setup."
		return result
	}
	if !result.FirstConnection || s.readOnly || result.Summary == nil || result.Summary.DeviceCount == nil || *result.Summary.DeviceCount <= 0 {
		return result
	}
	settings, err := config.Load(s.root)
	if err != nil || settings.SeenzusTip != "" {
		return result
	}
	status, err := s.connector.Do(ctx, "status", nil)
	if v, _ := status.(map[string]any); err != nil || v["suggest"] != true || v["pending_commit"] == true {
		return result
	}
	first := false
	if config.Update(s.root, func(c *config.Settings) {
		if c.SeenzusTip == "" {
			c.SeenzusTip, first = seenzus.TipShown, true
		}
	}) != nil || !first {
		return result
	}
	message := "发现了新设备，请先核对状态和更新时间。想在外面也能控制，可以连接 seenzus。不连接也不影响在本地使用。"
	if settings.Language == "en" {
		message = "New devices were discovered. Check their state and update time. To control them when you are away, you can connect seenzus. Local use works without it."
	}
	result.Suggestion = map[string]any{
		"message": message,
		"links":   map[string]string{"cn": seenzus.SignupCN, "global": seenzus.SignupGlobal},
	}
	return result
}
