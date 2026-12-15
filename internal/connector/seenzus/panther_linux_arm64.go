package seenzus

import (
	"context"

	"github.com/neuron-future/seenzus-gateway/internal/panther"
)

func startPanther(ctx context.Context, c *Connector) func() {
	if c.root != "/var/lib/seenzus-gateway" {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		panther.Run(ctx, func() (func() bool, panther.Provision) {
			s := &setupWindow{c: c}
			return s.active, s.provision
		})
	}()
	return func() { <-done }
}
