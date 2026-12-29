//go:build !darwin && !windows

package engine

func bridgeAuthorized() bool { return false }
