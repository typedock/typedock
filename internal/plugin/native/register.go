package native

import "github.com/typedock/typedock/internal/plugin"

// RegisterAll registers all bundled Go native plugins with the Manager (all toggleable ON/OFF in Admin).
func RegisterAll(mgr *plugin.Manager) {
	mgr.RegisterNative(NewBackupPlugin())
	mgr.RegisterNative(NewWordPressImportPlugin())
	mgr.RegisterNative(NewImageOptimizerPlugin())
	mgr.RegisterNative(NewCloudStoragePlugin())
}
