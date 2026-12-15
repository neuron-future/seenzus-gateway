//go:build !windows && !darwin

package config

func platformLocale() string { return "" }
