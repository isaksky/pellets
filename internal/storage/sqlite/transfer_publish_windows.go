//go:build windows

package sqlite

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// publishFileExclusive atomically moves tempPath to destPath without replacing
// any existing path.
func publishFileExclusive(tempPath, destPath string) error {
	from, err := windows.UTF16PtrFromString(tempPath)
	if err != nil {
		return exportWriteError(destPath, err)
	}
	to, err := windows.UTF16PtrFromString(destPath)
	if err != nil {
		return exportWriteError(destPath, err)
	}
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, os.ErrExist) {
			return exportPathExistsError(destPath)
		}
		return exportWriteError(destPath, err)
	}
	return nil
}
