//go:build !linux

package seenzus

func machineOrigins(string) map[string]string { return nil }
func machineTrust(string) map[string]bool     { return nil }
