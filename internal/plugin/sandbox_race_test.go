package plugin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPluginConcurrentSharedObjectResponseRaceSafe(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	slug := "race-cache"
	pDir := filepath.Join(cfg.PluginsDir, slug)
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := `{"slug":"race-cache","name":"Race Cache","version":"1.0.0","entry":"plugin.js","permissions":["routes"]}`
	jsCode := `
const shared = { count: 0, items: [] };
function init(ctx) {
  ctx.registerRoute("GET", "/data", function(req) {
    shared.count += 1;
    shared["k" + (shared.count % 8)] = shared.count;
    return { status: 200, json: shared };
  });
  ctx.registerRoute("GET", "/badfn", function(req) {
    return { status: 200, json: { fn: function() {} } };
  });
}
`
	if err := os.WriteFile(filepath.Join(pDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "plugin.js"), []byte(jsCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Enable(slug); err != nil {
		t.Fatalf("enable plugin: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				req := httptest.NewRequest(http.MethodGet, "/plugins/race-cache/data", nil)
				rec := httptest.NewRecorder()
				mgr.HandlePublicRoute(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent route status = %d body=%s", rec.Code, rec.Body.String())
					return
				}
			}
		}()
	}
	wg.Wait()

	// Returning a function inside the payload must be rejected cleanly with 500, not panic.
	badReq := httptest.NewRequest(http.MethodGet, "/plugins/race-cache/badfn", nil)
	badRec := httptest.NewRecorder()
	mgr.HandlePublicRoute(badRec, badReq)
	if badRec.Code != http.StatusInternalServerError {
		t.Fatalf("badfn route status = %d, want 500", badRec.Code)
	}
}
