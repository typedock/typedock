package plugin

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestTranslatorCapability(t *testing.T) {
	mgr, cfg, _ := setupPluginTestEnv(t)
	writeJSPlugin(t, cfg.PluginsDir, "translator-provider",
		`{"slug":"translator-provider","name":"Translator","version":"1.0.0","provides":["translator"]}`, `
ctx.registerCapability("translator", function (input) {
  if (input.from !== "en" || input.to !== "ja" || "secret" in input) throw new Error("unexpected input");
  if (input.title === "bad output") return { title: false };
  return { title: "ようこそ", body_markdown: input.body_markdown, excerpt: "", extra: "omit" };
});
`)
	if err := mgr.Enable("translator-provider"); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"from": " EN ", "to": "JA", "title": "Welcome", "body_markdown": "# Title", "excerpt": "", "secret": "omit"}
	value, err := mgr.callCapabilityContext(t.Context(), "", "translator", payload)
	out, ok := value.(map[string]any)
	if err != nil || !ok || len(out) != 3 || out["title"] != "ようこそ" || out["body_markdown"] != "# Title" || out["excerpt"] != "" {
		t.Fatalf("translation = %#v, %v", value, err)
	}
	for _, tc := range []struct{ key, value, errText string }{
		{"from", "../en", "from must be a locale code"},
		{"body_markdown", strings.Repeat("a", maxTranslationBytes+1), "text exceeds"},
		{"title", "bad output", "translator output"},
	} {
		before := payload[tc.key]
		payload[tc.key] = tc.value
		if _, err := mgr.callCapabilityContext(t.Context(), "", "translator", payload); err == nil || !strings.Contains(err.Error(), tc.errText) {
			t.Errorf("validation error = %v, want %q", err, tc.errText)
		}
		payload[tc.key] = before
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := mgr.callCapabilityContext(ctx, "", "translator", payload); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled capability error = %v", err)
	}
}
