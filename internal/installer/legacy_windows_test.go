package installer

import "golang.org/x/sys/windows"

// Windows administrators always resolve system Docker, ignoring PATH.
func init() {
	privilegedDockerLookup = windows.GetCurrentProcessToken().IsElevated()
}
