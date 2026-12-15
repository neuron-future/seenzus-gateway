//go:build windows

package config

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var getUserDefaultLocaleName = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetUserDefaultLocaleName")

func platformLocale() string {
	var name [85]uint16 // LOCALE_NAME_MAX_LENGTH, including the terminating NUL.
	n, _, _ := getUserDefaultLocaleName.Call(uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
	if n == 0 || n > uintptr(len(name)) {
		return ""
	}
	return windows.UTF16ToString(name[:n])
}
