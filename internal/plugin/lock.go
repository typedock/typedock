package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	pluginInstallLockTimeout = 10 * time.Second
	pluginInstallLockStale   = 2 * time.Minute
)

// ErrPluginInstallBusy is returned when another process or request holds the plugin mutation lock.
var ErrPluginInstallBusy = errors.New("another plugin installation or update is currently in progress")

// acquirePluginMutationLock serializes plugin install, update, and remove operations
// both within this process and across processes sharing the same DataDir / PluginsDir.
func (m *Manager) acquirePluginMutationLock(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.installMu.Lock()

	// Stateless deployments coordinate via DB conditional updates; no cross-process shared disk lock.
	if m.IsStateless() || m.Config == nil {
		return func() { m.installMu.Unlock() }, nil
	}

	lockDir := strings.TrimSpace(m.Config.DataDir)
	if lockDir == "" {
		lockDir = strings.TrimSpace(m.Config.PluginsDir)
	}
	if lockDir == "" {
		return func() { m.installMu.Unlock() }, nil
	}
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		m.installMu.Unlock()
		return nil, fmt.Errorf("prepare plugin lock directory: %w", err)
	}

	lockPath := filepath.Join(lockDir, ".plugins-install.lock")
	deadline := time.Now().Add(pluginInstallLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, wErr := fmt.Fprintf(f, "pid=%d ts=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano)); wErr != nil {
				slog.Debug("write plugin lock metadata failed", "path", lockPath, "err", wErr)
			}
			if closeErr := f.Close(); closeErr != nil {
				if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					slog.Debug("remove plugin lock after close error failed", "path", lockPath, "err", rmErr)
				}
				m.installMu.Unlock()
				return nil, fmt.Errorf("close plugin lock file: %w", closeErr)
			}
			return func() {
				if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					slog.Debug("remove plugin lock failed", "path", lockPath, "err", rmErr)
				}
				m.installMu.Unlock()
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			m.installMu.Unlock()
			return nil, fmt.Errorf("create plugin lock file: %w", err)
		}

		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > pluginInstallLockStale {
			if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				slog.Debug("remove stale plugin lock failed", "path", lockPath, "err", rmErr)
			}
			continue
		}
		if time.Now().After(deadline) {
			m.installMu.Unlock()
			return nil, ErrPluginInstallBusy
		}
		select {
		case <-ctx.Done():
			m.installMu.Unlock()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
