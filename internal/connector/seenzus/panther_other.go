//go:build !linux || !arm64

package seenzus

import "context"

func startPanther(context.Context, *Connector) func() { return func() {} }
