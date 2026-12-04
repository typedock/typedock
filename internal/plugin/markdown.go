package plugin

import (
	"bytes"
	"html"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const maxPluginMarkdownBytes = 64 * 1024

type safeURLTransformer struct{}

func (safeURLTransformer) Transform(node *ast.Document, _ text.Reader, _ parser.Context) {
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			if !isSafeMarkdownURL(string(v.Destination)) {
				v.Destination = []byte("#")
			}
		case *ast.AutoLink:
			u := string(v.URL(nil))
			if v.AutoLinkType == ast.AutoLinkURL && !isSafeMarkdownURL(u) {
				// Replace unsafe autolink with plain text
				p := n.Parent()
				if p != nil {
					p.RemoveChild(p, n)
				}
			}
		case *ast.Image:
			if !isSafeMarkdownURL(string(v.Destination)) {
				v.Destination = nil
			}
		}
		return ast.WalkContinue, nil
	})
}

func isSafeMarkdownURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "#") {
		// Reject protocol-relative //evil.example unless explicitly desired? Keep // safe? Better reject //.
		if strings.HasPrefix(s, "//") {
			return false
		}
		return true
	}
	// Reject any other explicit URI scheme (javascript:, vbscript:, data:, file:, etc.)
	if idx := strings.IndexAny(s, ":/?#"); idx >= 0 && s[idx] == ':' {
		return false
	}
	return true
}

var pluginSafeMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(
		parser.WithASTTransformers(
			util.Prioritized(safeURLTransformer{}, 100),
		),
	),
	goldmark.WithRendererOptions(
		gmhtml.WithHardWraps(),
	),
)

// RenderSafeMarkdown converts Markdown to sanitized HTML for drop-in plugins.
// Raw HTML is omitted (not rendered) and dangerous URI schemes are neutralized.
func RenderSafeMarkdown(input string) string {
	input = strings.ReplaceAll(input, "\r\n", "\n")
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	if len(input) > maxPluginMarkdownBytes {
		input = input[:maxPluginMarkdownBytes]
	}
	var buf bytes.Buffer
	if err := pluginSafeMarkdown.Convert([]byte(input), &buf); err != nil {
		return "<p>" + html.EscapeString(input) + "</p>"
	}
	out := strings.ReplaceAll(buf.String(), "<!-- raw HTML omitted -->", "")
	return strings.TrimSpace(out)
}
