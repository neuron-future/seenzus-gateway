//go:build !linux

package seenzus

func machineOrigins(string) map[string]string { return nil }
