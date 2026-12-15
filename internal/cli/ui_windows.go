//go:build windows

package cli

import "golang.org/x/sys/windows"

func openResource(link string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	dest, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, dest, nil, nil, windows.SW_SHOWNORMAL)
}
