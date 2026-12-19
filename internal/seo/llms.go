package seo

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/i18n"
)

const (
	llmsMaxPages = 50
	llmsMaxPosts = 50
)

var llmsTitleEscaper = strings.NewReplacer("[", `\[`, "]", `\]`)

// RenderLlmsTxt generates the /llms.txt Markdown index following the llmstxt.org convention.
func (s *Service) RenderLlmsTxt(r *http.Request) (string, error) {
	var info content.SiteInfo
	disallowAll := false
	custom := ""
	if s.Site != nil {
		info = s.Site.Info()
		disallowAll = s.Site.GetString("seo.robots_disallow_all", "0") == "1"
		custom = strings.TrimSpace(s.Site.GetString("seo.llms_txt", ""))
	}

	siteName := cleanLlmsText(info.Name)
	if siteName == "" {
		siteName = "TypeDock"
	}
	siteDesc := cleanLlmsText(info.Description)

	if disallowAll {
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n", siteName)
		if siteDesc != "" {
			fmt.Fprintf(&b, "\n> %s\n", siteDesc)
		}
		return b.String(), nil
	}

	locale := i18n.Locale(r.Context())
	if locale == "" {
		locale = info.Language
	}
	if custom != "" && locale == info.Language {
		return custom + "\n", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", siteName)
	if siteDesc != "" {
		fmt.Fprintf(&b, "\n> %s\n", siteDesc)
	}

	if s.Posts != nil {
		pages, _, err := s.Posts.List(content.PostFilter{
			Locale:   locale,
			PostType: "page",
			Status:   "published",
			Limit:    llmsMaxPages,
		})
		if err != nil {
			return "", err
		}
		var pageLines []string
		for _, p := range pages {
			if strings.Contains(strings.ToLower(p.Robots), "noindex") {
				continue
			}
			relPath := content.PostPublicPath(p, info)
			pageLines = append(pageLines, formatLlmsItem(p.Title, s.AbsoluteLocalizedURL(r, relPath, locale, info.Language), llmsPostSummary(p)))
		}
		writeLlmsSection(&b, "Pages", pageLines)

		posts, _, err := s.Posts.List(content.PostFilter{
			Locale:   locale,
			PostType: "post",
			Status:   "published",
			Limit:    llmsMaxPosts,
		})
		if err != nil {
			return "", err
		}
		var postLines []string
		for _, p := range posts {
			if strings.Contains(strings.ToLower(p.Robots), "noindex") {
				continue
			}
			mdURL := s.AbsoluteLocalizedURL(r, content.PostPublicPath(p, info)+".md", locale, info.Language)
			postLines = append(postLines, formatLlmsItem(p.Title, mdURL, llmsPostSummary(p)))
		}
		writeLlmsSection(&b, "Posts", postLines)
	}

	if s.External != nil && locale == info.Language {
		sources, err := s.External.ListMounted()
		if err != nil {
			return "", err
		}
		var srcLines []string
		for _, src := range sources {
			if !src.IncludeInSitemap || !src.IsMounted() {
				continue
			}
			label := src.Name
			if strings.TrimSpace(label) == "" {
				label = src.Slug
			}
			srcLines = append(srcLines, formatLlmsItem(label, s.AbsoluteURL(r, src.MountPath), src.Description))
		}
		writeLlmsSection(&b, "External Sources", srcLines)
	}

	optionalLines := []string{
		formatLlmsItem("Sitemap", s.AbsoluteURL(r, "/sitemap.xml"), "XML sitemap index"),
		formatLlmsItem("RSS Feed", s.AbsoluteLocalizedURL(r, "/feed", locale, info.Language), "Latest published posts in RSS 2.0"),
	}
	writeLlmsSection(&b, "Optional", optionalLines)

	return b.String(), nil
}

func writeLlmsSection(b *strings.Builder, heading string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(b, "\n## %s\n\n", heading)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func formatLlmsItem(title, urlStr, summary string) string {
	cleanTitle := escapeLlmsLinkTitle(cleanLlmsText(title))
	if cleanTitle == "" {
		cleanTitle = urlStr
	}
	cleanSummary := cleanLlmsText(summary)
	if cleanSummary != "" {
		return fmt.Sprintf("- [%s](%s): %s", cleanTitle, urlStr, cleanSummary)
	}
	return fmt.Sprintf("- [%s](%s)", cleanTitle, urlStr)
}

func llmsPostSummary(p *content.Post) string {
	if p == nil {
		return ""
	}
	if s := cleanLlmsText(p.MetaDescription); s != "" {
		return s
	}
	if s := cleanLlmsText(p.Excerpt); s != "" {
		return s
	}
	// PlainTextFromPost stops before reader_gate so gated content is never leaked.
	return cleanLlmsText(content.TruncatePlainText(content.PlainTextFromPost(p.Body, p.BodyMarkdown), 160))
}

func cleanLlmsText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func escapeLlmsLinkTitle(s string) string {
	return llmsTitleEscaper.Replace(s)
}
