package admin

import (
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/theme"
)

func init() {
	if en := adminTranslations["en"]; en != nil {
		en["editor.template"] = "Template"
		en["editor.template_default"] = "Default"
		en["editor.template_inherit_prefix"] = "Inherit from parent"
		en["editor.template_hint_page"] = "Child pages set to Default automatically inherit this page's template."
	}
	if ja := adminTranslations["ja"]; ja != nil {
		ja["editor.template"] = "テンプレート"
		ja["editor.template_default"] = "デフォルト"
		ja["editor.template_inherit_prefix"] = "親ページから継承"
		ja["editor.template_hint_page"] = "子ページが「デフォルト」の場合、親ページのテンプレートを自動で引き継ぎます。"
	}
}

func (h *Handler) buildTemplateSelectorData(p *content.Post, postType string, allPages []*content.Post) ([]map[string]any, string, map[string]string) {
	var discovered []theme.CustomTemplateOption
	if h.ThemeLoader != nil {
		discovered = h.ThemeLoader.ListCustomTemplates(postType)
	}

	labelByName := make(map[string]string, len(discovered))
	rows := make([]map[string]any, 0, len(discovered)+1)
	selected := strings.TrimSpace(p.Template)
	foundSelected := selected == ""

	for _, opt := range discovered {
		labelByName[opt.Name] = opt.Label
		isSel := selected != "" && (selected == opt.Name || selected == opt.File)
		if isSel {
			foundSelected = true
		}
		rows = append(rows, map[string]any{
			"Name":     opt.Name,
			"Label":    opt.Label,
			"Selected": isSel,
		})
	}

	// Preserve a previously stored template from another theme so saving other edits won't silently drop it.
	if selected != "" && !foundSelected {
		norm := strings.TrimSuffix(selected, ".html")
		rows = append(rows, map[string]any{
			"Name":     norm,
			"Label":    norm + " (not in active theme)",
			"Selected": true,
		})
	}

	inheritedLabel := ""
	effectiveLabelByPageID := map[string]string{}
	if postType == "page" {
		byID := make(map[string]*content.Post, len(allPages))
		for _, pg := range allPages {
			byID[pg.ID] = pg
		}
		resolveEffective := func(startID string) string {
			seen := map[string]bool{}
			curID := startID
			for depth := 0; depth < 10 && curID != ""; depth++ {
				if seen[curID] {
					break
				}
				seen[curID] = true
				pg := byID[curID]
				if pg == nil {
					break
				}
				if t := strings.TrimSuffix(strings.TrimSpace(pg.Template), ".html"); t != "" {
					if lbl, ok := labelByName[t]; ok {
						return lbl
					}
					return t
				}
				curID = pg.ParentID
			}
			return ""
		}
		for _, pg := range allPages {
			if lbl := resolveEffective(pg.ID); lbl != "" {
				effectiveLabelByPageID[pg.ID] = lbl
			}
		}
		if p.ParentID != "" {
			inheritedLabel = resolveEffective(p.ParentID)
		}
	}

	return rows, inheritedLabel, effectiveLabelByPageID
}

func sanitizeTemplateInput(postType, raw string) string {
	return theme.NormalizeCustomTemplate(postType, raw)
}
