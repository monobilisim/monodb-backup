package notify

import (
	"strings"

	"golang.org/x/sys/windows"
)

// diskUsage gives the size of the volume holding path, the bytes used and the bytes free
// for the current user.
func diskUsage(path string) (size, used, avail uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, 0, 0, err
	}
	return total, total - totalFree, free, nil
}

// shareLocation gives path when it is a UNC path to a network share, or "".
func shareLocation(path string) string {
	if strings.HasPrefix(path, `\\`) {
		return path
	}
	return ""
}
