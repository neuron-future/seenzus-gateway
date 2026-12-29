//go:build !linux

package config

func ValidateSystemInstall(root string) error { return ValidateSystemData(root) }
