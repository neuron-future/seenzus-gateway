package seenzus

import (
	"context"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type setupWindow struct {
	c      *Connector
	invite *directPair // protected by c.life
}

func (s *setupWindow) available() bool {
	c := s.c
	if c.parent == nil || c.parent.Err() != nil || c.pending.Load() || c.committing || c.pairing != s.invite {
		return false
	}
	if s.invite != nil && !time.Now().Before(s.invite.expires) {
		return false
	}
	b, err := c.load()
	return err == nil && b.Broker == "" && b.Pending == nil && !b.Retiring
}

func (s *setupWindow) active() bool {
	s.c.life.Lock()
	defer s.c.life.Unlock()
	return s.available()
}

func (s *setupWindow) provision(ctx context.Context, environment, claimHash string, connect func() error) (string, error) {
	c := s.c
	c.life.Lock()
	if ctx.Err() != nil || c.provisioning || s.invite != nil || !s.available() || !browserKey.MatchString(claimHash) {
		c.life.Unlock()
		return "", invalid()
	}
	c.provisioning = true
	c.life.Unlock()
	// NetworkManager association can take tens of seconds. Keep status and
	// daemon shutdown responsive, while reserving bind/unbind for this attempt.
	err := connect()
	c.life.Lock()
	defer c.life.Unlock()
	defer func() { c.provisioning = false }()
	if err != nil || ctx.Err() != nil || !s.available() {
		return "", unavailable()
	}
	_, err = c.directWithClaim(ctx, Binding{}, object{"mode": "relay", "environment": environment, "expected_invitation_id": ""}, claimHash)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil || c.pairing == nil || len(c.pairing.cloud.ID) != 28 {
		c.clearPair()
		return "", unavailable()
	}
	s.invite = c.pairing
	return s.invite.cloud.ID, nil
}

func provisioningBusy() error {
	return config.NewError(3, "pairing_busy", "Wait for Wi-Fi provisioning to finish.")
}
