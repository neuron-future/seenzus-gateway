//go:build !linux

package config

func ValidateSystemInstall(root string) error { return ValidateSystemData(root) }

func lanMountSafe(string) bool { return true }
