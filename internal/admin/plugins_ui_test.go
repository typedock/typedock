package admin

import (
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/plugin"
)

func TestBuildInstalledPluginRowCapabilities(t *testing.T) {
	loc := &adminCatalog{}
	enTr := loc.translator("en")
	jaTr := loc.translator("ja")

	// 1. External Source provider (e.g. github-docs / ical-events)
	ghInfo := plugin.PluginInfo{
		Manifest: &plugin.Manifest{
			Slug:    "github-docs",
			Name:    "GitHub Docs Provider",
			Version: "1.0.0",
			Author:  "TypeDock",
		},
		Capabilities: plugin.PluginCapabilities{
			HasSource:       true,
			SourceProviders: []string{"github_docs"},
		},
	}
	enRow := buildInstalledPluginRow(enTr, ghInfo)
	if len(enRow.FeatureBadges) != 1 || enRow.FeatureBadges[0].Label != "source: github_docs" || enRow.FeatureBadges[0].Class != "badge-muted" {
		t.Fatalf("unexpected EN external source badges: %+v", enRow.FeatureBadges)
	}

	// 2. Mail provider
	mailInfo := plugin.PluginInfo{
		Manifest: &plugin.Manifest{
			Slug:     "resend-mail",
			Name:     "Resend Mail",
			Version:  "1.0.0",
			Provides: []string{"mail"},
		},
		Capabilities: plugin.PluginCapabilities{
			HasAdminUI: true,
		},
	}
	mailJA := buildInstalledPluginRow(jaTr, mailInfo)
	if len(mailJA.FeatureBadges) != 2 || mailJA.FeatureBadges[0].Label != "mail" || mailJA.FeatureBadges[0].Class != "badge-muted" || mailJA.FeatureBadges[1].Label != "管理画面" {
		t.Fatalf("unexpected JA mail badges: %+v", mailJA.FeatureBadges)
	}

	// 3. Multi-block plugin (e.g. advanced-blocks)
	blocksInfo := plugin.PluginInfo{
		Manifest: &plugin.Manifest{
			Slug:    "advanced-blocks",
			Name:    "Advanced Blocks",
			Version: "1.2.0",
		},
		Capabilities: plugin.PluginCapabilities{
			HasBlocks:  true,
			Components: []string{"callout", "cta_button", "faq_item", "speech_bubble"},
			HasAdminUI: true,
		},
	}
	blocksJA := buildInstalledPluginRow(jaTr, blocksInfo)
	if len(blocksJA.FeatureBadges) != 2 || blocksJA.FeatureBadges[0].Label != "ブロック ×4" || blocksJA.FeatureBadges[0].Class != "badge-muted" || !strings.Contains(blocksJA.FeatureBadges[0].Title, "speech_bubble") {
		t.Fatalf("unexpected JA blocks badges: %+v", blocksJA.FeatureBadges)
	}
}
