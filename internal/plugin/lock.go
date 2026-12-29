package plugin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/db"
)

const (
	pluginInstallLockTimeout = 10 * time.Second
	pluginInstallLockStale   = 2 * time.Minute
)

// ErrPluginInstallBusy is returned when another process or request holds the plugin mutation lock.
var ErrPluginInstallBusy = errors.New("another plugin installation, update, or state change is currently in progress")

// acquirePluginSlugLock serializes all state-changing operations for a given plugin slug
// (managed install/update/remove, manual ZIP replace, enable/disable, rollback, restore-bundled)
// both within this process and across processes/instances sharing the same database.
func (m *Manager) acquirePluginSlugLock(ctx context.Context, slug string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	slug = strings.TrimSpace(slug)
	localMu := m.localSlugMutex(slug)
	localMu.Lock()

	if m.DB == nil {
		return func() { localMu.Unlock() }, nil
	}
	unlockDB, err := m.DB.AcquireOptionLock(ctx, "plugin.op."+slug, pluginInstallLockTimeout, pluginInstallLockStale)
	if err != nil {
		localMu.Unlock()
		if errors.Is(err, db.ErrOptionLockBusy) {
			return nil, ErrPluginInstallBusy
		}
		return nil, err
	}
	return func() {
		unlockDB()
		localMu.Unlock()
	}, nil
}

func (m *Manager) localSlugMutex(slug string) *sync.Mutex {
	m.slugLocksMu.Lock()
	defer m.slugLocksMu.Unlock()
	if m.slugLocks == nil {
		m.slugLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := m.slugLocks[slug]
	if !ok {
		mu = &sync.Mutex{}
		m.slugLocks[slug] = mu
	}
	return mu
}
