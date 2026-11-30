package system

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"focusd/assets"
)

// EnsureToastIcon makes the bundled image available to Windows, including
// when Focusd runs from its portable archive.
func EnsureToastIcon() (string, error) {
	dir := GetInstallDir()
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("notification icon requires an absolute profile path")
	}
	path := filepath.Join(dir, "focusd-toast.png")
	if err := validatePrivateFilePath(path); err != nil {
		return "", err
	}
	if info, err := os.Stat(path); err == nil && info.Size() == int64(len(assets.ToastIconPNG)) {
		if content, err := os.ReadFile(path); err == nil && string(content) == assets.ToastIconPNG {
			return path, nil
		}
	}
	if err := WritePrivateFileAtomic(path, func(writer io.Writer) error {
		_, err := io.WriteString(writer, assets.ToastIconPNG)
		return err
	}); err != nil {
		return "", err
	}
	return path, nil
}
