package installer

import (
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
	"os"
)

const cacheFlags = 0

func safeCacheHandle(f *os.File, dir bool) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil &&
		(dir || info.NumberOfLinks == 1) && config.UpdateHandleSafe(f, false)
}
