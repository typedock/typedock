package content

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ComponentMarkdownFunc renders a componentBlock as public Markdown.
// Returning an empty string omits the block from the Markdown output.
type ComponentMarkdownFunc func(componentType string, params map[string]any) (string, error)

// RenderPostMarkdown generates a clean public Markdown representation (stopping at reader_gate)
// with YAML frontmatter for TypeDock's /{postsSlug}/{slug}.md endpoint.
func RenderPostMarkdown(post *Post) string {
	return RenderPostMarkdownWithOptions(post, false)
}

// RenderPostMarkdownWithOptions generates Markdown with YAML frontmatter; when allowGated is false,
// content after reader_gate is omitted. An optional component renderer converts custom
// componentBlock nodes (such as plugin blocks) to Markdown.
func RenderPostMarkdownWithOptions(post *Post, allowGated bool, renderComponent ...ComponentMarkdownFunc) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("title: " + yamlQuote(post.Title) + "\n")
	b.WriteString("slug: " + yamlQuote(post.Slug) + "\n")
	if post.PublishedAt != "" {
		b.WriteString("date: " + yamlQuote(post.PublishedAt) + "\n")
	}
	if post.AuthorName != "" {
		b.WriteString("author: " + yamlQuote(post.AuthorName) + "\n")
	}
	if post.MetaDescription != "" {
		b.WriteString("description: " + yamlQuote(post.MetaDescription) + "\n")
	} else if post.Excerpt != "" {
		b.WriteString("description: " + yamlQuote(post.Excerpt) + "\n")
	}
	if len(post.Categories) > 0 {
		names := make([]string, len(post.Categories))
		for i, c := range post.Categories {
			names[i] = yamlQuote(c.Name)
		}
		b.WriteString("categories: [" + strings.Join(names, ", ") + "]\n")
	}
	if len(post.Tags) > 0 {
		names := make([]string, len(post.Tags))
		for i, t := range post.Tags {
			names[i] = yamlQuote(t.Name)
		}
		b.WriteString("tags: [" + strings.Join(names, ", ") + "]\n")
	}
	b.WriteString("---\n\n")
	b.WriteString("# " + post.Title + "\n\n")

	bodyMD := TiptapToMarkdownWithOptions(post.Body, allowGated, renderComponent...)
	if bodyMD == "" && post.BodyMarkdown != "" && (allowGated || !HasReaderGate(post.Body)) {
		bodyMD = post.BodyMarkdown
	}
	b.WriteString(strings.TrimSpace(bodyMD))
	b.WriteString("\n")
	return b.String()
}

// TiptapToMarkdown converts a Tiptap JSON document into public Markdown (stopping at reader_gate).
func TiptapToMarkdown(raw string) string {
	return TiptapToMarkdownWithOptions(raw, false)
}

// TiptapToMarkdownWithOptions converts a Tiptap JSON document into Markdown.
// When allowGated is false, output stops at the first reader_gate block. An optional
// component renderer converts custom componentBlock nodes to Markdown.
func TiptapToMarkdownWithOptions(raw string, allowGated bool, renderComponent ...ComponentMarkdownFunc) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return raw
	}
	if strVal(doc["type"]) != "doc" {
		return ""
	}
	var compFn ComponentMarkdownFunc
	if len(renderComponent) > 0 {
		compFn = renderComponent[0]
	}
	stopped := false
	return strings.TrimSpace(renderMDNodes(sliceVal(doc["content"]), "", allowGated, compFn, &stopped))
}

func renderMDNodes(nodes []any, indent string, allowGated bool, renderComponent ComponentMarkdownFunc, stopped *bool) string {
	var blocks []string
	for _, n := range nodes {
		if *stopped {
			break
		}
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if isReaderGateNode(m) {
			if !allowGated {
				*stopped = true
				break
			}
			continue
		}
		if s := renderMDNode(m, indent, allowGated, renderComponent, stopped); s != "" {
			blocks = append(blocks, s)
		}
	}
	return strings.Join(blocks, "\n\n")
}

func renderMDNode(node map[string]any, indent string, allowGated bool, renderComponent ComponentMarkdownFunc, stopped *bool) string {
	switch strVal(node["type"]) {
	case "heading":
		level := intVal(mapVal(node["attrs"])["level"], 2)
		if level < 1 || level > 6 {
			level = 2
		}
		return strings.Repeat("#", level) + " " + renderMDInline(sliceVal(node["content"]))
	case "paragraph":
		return indent + renderMDInline(sliceVal(node["content"]))
	case "bulletList":
		var lines []string
		for _, item := range sliceVal(node["content"]) {
			if *stopped {
				break
			}
			if im, ok := item.(map[string]any); ok {
				if rendered := strings.TrimSpace(renderMDNodes(sliceVal(im["content"]), indent+"  ", allowGated, renderComponent, stopped)); rendered != "" {
					lines = append(lines, indent+"- "+rendered)
				}
			}
		}
		return strings.Join(lines, "\n")
	case "orderedList":
		var lines []string
		for i, item := range sliceVal(node["content"]) {
			if *stopped {
				break
			}
			if im, ok := item.(map[string]any); ok {
				if rendered := strings.TrimSpace(renderMDNodes(sliceVal(im["content"]), indent+"   ", allowGated, renderComponent, stopped)); rendered != "" {
					lines = append(lines, fmt.Sprintf("%s%d. %s", indent, i+1, rendered))
				}
			}
		}
		return strings.Join(lines, "\n")
	case "blockquote":
		inner := renderMDNodes(sliceVal(node["content"]), "", allowGated, renderComponent, stopped)
		if strings.TrimSpace(inner) == "" {
			return ""
		}
		var lines []string
		for _, line := range strings.Split(inner, "\n") {
			lines = append(lines, "> "+line)
		}
		return strings.Join(lines, "\n")
	case "codeBlock":
		lang := strVal(mapVal(node["attrs"])["language"])
		return "```" + lang + "\n" + nodeText(node) + "\n```"
	case "horizontalRule":
		return "---"
	case "image":
		attrs := mapVal(node["attrs"])
		src := strVal(attrs["src"])
		if src == "" {
			return ""
		}
		alt := strVal(attrs["alt"])
		return fmt.Sprintf("![%s](%s)", alt, src)
	case "bookmark", "linkCard":
		attrs := mapVal(node["attrs"])
		u := strVal(attrs["url"])
		title := strVal(attrs["title"])
		if title == "" {
			title = u
		}
		return fmt.Sprintf("[%s](%s)", title, u)
	case "embed", "oembed":
		u := strVal(mapVal(node["attrs"])["url"])
		if u == "" {
			return ""
		}
		return fmt.Sprintf("<%s>", u)
	case "table":
		return renderMDTable(node, allowGated, renderComponent, stopped)
	case "componentBlock":
		if renderComponent == nil {
			return ""
		}
		attrs := mapVal(node["attrs"])
		compType := strings.TrimSpace(strVal(attrs["component"]))
		if compType == "" {
			return ""
		}
		out, err := renderComponent(compType, mapVal(attrs["params"]))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(out)
	default:
		return renderMDNodes(sliceVal(node["content"]), indent, allowGated, renderComponent, stopped)
	}
}

func renderMDTable(node map[string]any, allowGated bool, renderComponent ComponentMarkdownFunc, stopped *bool) string {
	rows := sliceVal(node["content"])
	if len(rows) == 0 {
		return ""
	}
	var lines []string
	emittedHeader := false
	for _, r := range rows {
		if *stopped {
			break
		}
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		var cells []string
		for _, c := range sliceVal(rm["content"]) {
			if *stopped {
				break
			}
			if cm, ok := c.(map[string]any); ok {
				txt := strings.TrimSpace(renderMDNodes(sliceVal(cm["content"]), "", allowGated, renderComponent, stopped))
				txt = strings.ReplaceAll(txt, "\n\n", "<br>")
				txt = strings.ReplaceAll(txt, "  \n", "<br>")
				txt = strings.ReplaceAll(txt, "\n", " ")
				cells = append(cells, strings.ReplaceAll(txt, "|", `\|`))
			}
		}
		if len(cells) == 0 {
			continue
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if !emittedHeader {
			seps := make([]string, len(cells))
			for i := range seps {
				seps[i] = "---"
			}
			lines = append(lines, "| "+strings.Join(seps, " | ")+" |")
			emittedHeader = true
		}
	}
	return strings.Join(lines, "\n")
}

func renderMDInline(nodes []any) string {
	var b strings.Builder
	for _, n := range nodes {
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		switch strVal(m["type"]) {
		case "text":
			text := strVal(m["text"])
			for _, mk := range sliceVal(m["marks"]) {
				mark, ok := mk.(map[string]any)
				if !ok {
					continue
				}
				switch strVal(mark["type"]) {
				case "bold", "strong":
					text = "**" + text + "**"
				case "italic", "em":
					text = "*" + text + "*"
				case "strike":
					text = "~~" + text + "~~"
				case "code":
					text = "`" + text + "`"
				case "link":
					href := strVal(mapVal(mark["attrs"])["href"])
					if href != "" {
						text = fmt.Sprintf("[%s](%s)", text, href)
					}
				}
			}
			b.WriteString(text)
		case "hardBreak":
			b.WriteString("  \n")
		}
	}
	return b.String()
}

func yamlQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", " ")
	return `"` + s + `"`
}
