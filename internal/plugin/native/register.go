package native

import "github.com/typedock/typedock/internal/plugin"

// RegisterAll is retained as a no-op hook for backward compatibility.
// The former bundled Go native modules (cloud-storage, image-optimizer, import-wordpress, backup)
// are now always-available core features configured under Admin Settings (Media and Data).
func RegisterAll(_ *plugin.Manager) {}
