// Package web contains the compiled dashboard shipped in the seenzus-gateway executable.
package web

import "embed"

//go:embed dist
var Assets embed.FS
