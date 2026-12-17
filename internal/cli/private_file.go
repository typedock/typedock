package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// WritePrivateFile atomically writes data to path with 0600 permissions, refusing symlinks
// and tightening permissions on existing files.
func WritePrivateFile(path string, data []byte) (err error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("output path is empty")
	}
	if err := rejectSymlink(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".typedock-private-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) && err == nil {
				err = rmErr
			}
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmpFile.Chmod(0o600); err != nil {
			closeErr := tmpFile.Close()
			return errors.Join(fmt.Errorf("chmod temp file: %w", err), closeErr)
		}
	}
	if _, err := tmpFile.Write(data); err != nil {
		closeErr := tmpFile.Close()
		return errors.Join(fmt.Errorf("write temp file: %w", err), closeErr)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := rejectSymlink(path); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("move private file into place: %w", err)
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("chmod private file: %w", err)
		}
	}
	return nil
}

// WritePrivateJSONFile marshals v as pretty-printed JSON and writes it via WritePrivateFile.
func WritePrivateJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return WritePrivateFile(path, b)
}

func rejectSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlink %q", path)
	}
	if info.IsDir() {
		return fmt.Errorf("output path %q is a directory", path)
	}
	return nil
}
