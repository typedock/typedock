package theme

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/flosch/pongo2/v6"
)

func TestLoaderManifestMtimeCacheAndOverrideDetection(t *testing.T) {
	tmp := t.TempDir()
	defLayouts := filepath.Join(tmp, "default", "layouts")
	customLayouts := filepath.Join(tmp, "custom", "layouts")
	if err := os.MkdirAll(defLayouts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(customLayouts, 0o755); err != nil {
		t.Fatal(err)
	}
	defManifest := filepath.Join(tmp, "default", "theme.json")
	customManifest := filepath.Join(tmp, "custom", "theme.json")
	_ = os.WriteFile(defManifest, []byte(`{"name":"Default V1"}`), 0o644)
	_ = os.WriteFile(customManifest, []byte(`{"name":"Custom V1"}`), 0o644)
	_ = os.WriteFile(filepath.Join(defLayouts, "page.html"), []byte(`<p>Default Page</p>`), 0o644)

	loader := NewLoader(tmp, nil, nil)
	m1, err := loader.Load("default")
	if err != nil || m1.Name != "Default V1" {
		t.Fatalf("Load V1 = %+v, err=%v", m1, err)
	}
	// Cached hit returns same pointer
	m1Cached, err := loader.Load("default")
	if err != nil || m1Cached != m1 {
		t.Fatalf("expected cached manifest pointer reuse")
	}

	// Updating theme.json with newer mtime invalidates cache immediately.
	_ = os.WriteFile(defManifest, []byte(`{"name":"Default V2"}`), 0o644)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(defManifest, future, future)
	m2, err := loader.Load("default")
	if err != nil || m2.Name != "Default V2" {
		t.Fatalf("Load V2 = %+v, err=%v", m2, err)
	}

	// Engine fallback to default + adding new active-theme override must immediately pick up override.
	eng := NewEngine(loader, NewSettingsService(nil), nil, nil)
	tpl1, err := eng.getTemplate("custom", "layouts/page.html")
	if err != nil {
		t.Fatalf("getTemplate fallback: %v", err)
	}
	out1, _ := tpl1.Execute(nil)
	if out1 != "<p>Default Page</p>" {
		t.Fatalf("out1 = %q, want <p>Default Page</p>", out1)
	}

	// Drop a new override file into custom/layouts/page.html
	_ = os.WriteFile(filepath.Join(customLayouts, "page.html"), []byte(`<p>Custom Override</p>`), 0o644)
	tpl2, err := eng.getTemplate("custom", "layouts/page.html")
	if err != nil {
		t.Fatalf("getTemplate override: %v", err)
	}
	out2, _ := tpl2.Execute(nil)
	if out2 != "<p>Custom Override</p>" {
		t.Fatalf("out2 = %q, want <p>Custom Override</p>", out2)
	}
}

func TestEngineConcurrentDynamicIncludeNoRace(t *testing.T) {
	tmp := t.TempDir()
	defLayouts := filepath.Join(tmp, "default", "layouts")
	defPartials := filepath.Join(tmp, "default", "partials")
	customPartials := filepath.Join(tmp, "custom", "partials")
	for _, d := range []string{defLayouts, defPartials, customPartials} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(tmp, "default", "theme.json"), []byte(`{"name":"Default"}`), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "custom", "theme.json"), []byte(`{"name":"Custom"}`), 0o644)
	_ = os.WriteFile(filepath.Join(defLayouts, "dynamic.html"), []byte(`<div>{% include partial_name %}</div>`), 0o644)

	const numPartials = 6
	for i := 0; i < numPartials; i++ {
		name := fmt.Sprintf("p%d.html", i)
		_ = os.WriteFile(filepath.Join(defPartials, name), []byte(fmt.Sprintf("default-%d", i)), 0o644)
		if i%2 == 1 {
			_ = os.WriteFile(filepath.Join(customPartials, name), []byte(fmt.Sprintf("custom-%d", i)), 0o644)
		}
	}

	loader := NewLoader(tmp, nil, nil)
	eng := NewEngine(loader, NewSettingsService(nil), nil, nil)

	// Compile once into cache, then execute dynamic includes concurrently across goroutines.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for iter := 0; iter < 15; iter++ {
				idx := (gid + iter) % numPartials
				tpl, err := eng.getTemplate("custom", "layouts/dynamic.html")
				if err != nil {
					errCh <- err
					return
				}
				out, err := tpl.Execute(pongo2.Context{
					"partial_name": fmt.Sprintf("partials/p%d.html", idx),
				})
				if err != nil {
					errCh <- err
					return
				}
				want := fmt.Sprintf("<div>default-%d</div>", idx)
				if idx%2 == 1 {
					want = fmt.Sprintf("<div>custom-%d</div>", idx)
				}
				if out != want {
					errCh <- fmt.Errorf("got %q, want %q", out, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Dropping a new override for p0.html (previously missing in custom) must invalidate cache.
	_ = os.WriteFile(filepath.Join(customPartials, "p0.html"), []byte("custom-override-0"), 0o644)
	tpl, err := eng.getTemplate("custom", "layouts/dynamic.html")
	if err != nil {
		t.Fatalf("getTemplate after override: %v", err)
	}
	out, err := tpl.Execute(pongo2.Context{"partial_name": "partials/p0.html"})
	if err != nil {
		t.Fatalf("Execute after override: %v", err)
	}
	if out != "<div>custom-override-0</div>" {
		t.Fatalf("out = %q, want <div>custom-override-0</div>", out)
	}
}
