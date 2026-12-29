//go:build !windows && !darwin

package desktop

import (
	"context"

	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

func show(string, bool) bool                                          { return false }
func launch(context.Context, installer.Options, string, []string) int { return 1 }
