//go:build !windows

package sqlite

import (
	"errors"
	"os"
	"path/filepath"
)

// publishFileExclusive atomically publishes tempPath at destPath without ever
// overwriting an existing path, even under concurrent races.
func publishFileExclusive(tempPath, destPath string) error {
	if err := os.Link(tempPath, destPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return exportPathExistsError(destPath)
		}
		return exportWriteError(destPath, err)
	}
	if err := os.Remove(tempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return exportWriteError(destPath, err)
	}
	if dir, err := os.Open(filepath.Dir(destPath)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}
