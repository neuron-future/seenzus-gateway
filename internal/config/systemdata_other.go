//go:build !linux && !windows

package config

func ValidateSystemData(string) error  { return nil }
func ValidateControlData(string) error { return nil }
