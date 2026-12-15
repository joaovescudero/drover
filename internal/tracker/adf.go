package tracker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// adfNode is a node of an Atlassian Document Format tree.
type adfNode struct {
	Type    string         `json:"type"`
	Text    string         `json:"text,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Marks   []adfMark      `json:"marks,omitempty"`
	Content []adfNode      `json:"content,omitempty"`
	Version int            `json:"version,omitempty"`
}

type adfMark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// adfFieldToText converts a Jira rich-text field (ADF object, plain string or
// null) to readable markdown-ish text.
func adfFieldToText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var n adfNode
	if err := json.Unmarshal(raw, &n); err != nil {
		return ""
	}
	return ADFToText(n)
}

// ADFToText renders an ADF document as markdown-ish plain text.
func ADFToText(n adfNode) string {
	return strings.TrimSpace(renderBlock(n))
}

func attrString(attrs map[string]any, key string) string {
	if attrs == nil {
		return ""
	}
	switch v := attrs[key].(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%g", v)
	}
	return ""
}

// renderBlocks renders a sequence of block nodes separated by blank lines.
func renderBlocks(nodes []adfNode) string {
	parts := make([]string, 0, len(nodes))
	for _, c := range nodes {
		if s := renderBlock(c); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

func renderBlock(n adfNode) string {
	switch n.Type {
	case "doc":
		return renderBlocks(n.Content)
	case "paragraph":
		return renderInline(n.Content)
	case "heading":
		level := 1
		if l, ok := n.Attrs["level"].(float64); ok && l >= 1 && l <= 6 {
			level = int(l)
		}
		return strings.Repeat("#", level) + " " + renderInline(n.Content)
	case "bulletList", "orderedList":
		return renderList(n)
	case "listItem":
		return renderListItem(n, "- ")
	case "taskList":
		return renderList(n)
	case "codeBlock":
		lang := attrString(n.Attrs, "language")
		return "```" + lang + "\n" + plainText(n.Content) + "\n```"
	case "blockquote":
		return prefixLines(renderBlocks(n.Content), "> ", "> ")
	case "rule":
		return "---"
	case "mediaSingle", "mediaGroup", "media", "mediaInline":
		return "[attachment]"
	case "table":
		return renderTable(n)
	case "panel", "expand", "nestedExpand", "layoutSection", "layoutColumn", "bodiedExtension":
		title := attrString(n.Attrs, "title")
		body := renderBlocks(n.Content)
		if title != "" {
			return "**" + title + "**\n" + body
		}
		return body
	case "blockCard", "embedCard":
		return attrString(n.Attrs, "url")
	case "text", "hardBreak", "mention", "inlineCard", "emoji", "date", "status":
		return renderInline([]adfNode{n})
	}
	// Unknown node: best effort.
	if len(n.Content) > 0 {
		if isInlineContent(n.Content) {
			return renderInline(n.Content)
		}
		return renderBlocks(n.Content)
	}
	return n.Text
}

func isInlineContent(nodes []adfNode) bool {
	for _, c := range nodes {
		switch c.Type {
		case "text", "hardBreak", "mention", "inlineCard", "emoji", "date", "status":
		default:
			return false
		}
	}
	return true
}

func renderList(n adfNode) string {
	lines := make([]string, 0, len(n.Content))
	start := 1
	if s, ok := n.Attrs["order"].(float64); ok && s > 0 {
		start = int(s)
	}
	for i, item := range n.Content {
		marker := "- "
		switch {
		case n.Type == "orderedList":
			marker = fmt.Sprintf("%d. ", start+i)
		case item.Type == "taskItem":
			if attrString(item.Attrs, "state") == "DONE" {
				marker = "- [x] "
			} else {
				marker = "- [ ] "
			}
		}
		lines = append(lines, renderListItem(item, marker))
	}
	return strings.Join(lines, "\n")
}

func renderListItem(n adfNode, marker string) string {
	var parts []string
	if isInlineContent(n.Content) {
		parts = append(parts, renderInline(n.Content))
	} else {
		for _, c := range n.Content {
			if s := renderBlock(c); strings.TrimSpace(s) != "" {
				parts = append(parts, s)
			}
		}
	}
	return prefixLines(strings.Join(parts, "\n"), marker, strings.Repeat(" ", len(marker)))
}

func prefixLines(s, first, rest string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = first + lines[i]
		} else {
			lines[i] = rest + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func renderTable(n adfNode) string {
	var rows []string
	for ri, row := range n.Content {
		var cells []string
		header := false
		for _, cell := range row.Content {
			if cell.Type == "tableHeader" {
				header = true
			}
			txt := strings.ReplaceAll(renderBlocks(cell.Content), "\n", " ")
			cells = append(cells, strings.TrimSpace(txt))
		}
		rows = append(rows, "| "+strings.Join(cells, " | ")+" |")
		if ri == 0 && header {
			seps := make([]string, len(cells))
			for i := range seps {
				seps[i] = "---"
			}
			rows = append(rows, "| "+strings.Join(seps, " | ")+" |")
		}
	}
	return strings.Join(rows, "\n")
}

func renderInline(nodes []adfNode) string {
	var b strings.Builder
	for _, n := range nodes {
		switch n.Type {
		case "text":
			b.WriteString(applyMarks(n.Text, n.Marks))
		case "hardBreak":
			b.WriteString("\n")
		case "mention":
			t := attrString(n.Attrs, "text")
			if t == "" {
				t = "@" + attrString(n.Attrs, "id")
			} else if !strings.HasPrefix(t, "@") {
				t = "@" + t
			}
			b.WriteString(t)
		case "inlineCard", "blockCard", "embedCard":
			b.WriteString(attrString(n.Attrs, "url"))
		case "emoji":
			t := attrString(n.Attrs, "text")
			if t == "" {
				t = attrString(n.Attrs, "shortName")
			}
			b.WriteString(t)
		case "date":
			b.WriteString(attrString(n.Attrs, "timestamp"))
		case "status":
			b.WriteString("[" + attrString(n.Attrs, "text") + "]")
		case "mediaInline", "media":
			b.WriteString("[attachment]")
		default:
			b.WriteString(renderBlock(n))
		}
	}
	return b.String()
}

func applyMarks(text string, marks []adfMark) string {
	var href string
	code := false
	for _, m := range marks {
		switch m.Type {
		case "code":
			code = true
		case "link":
			href = attrString(m.Attrs, "href")
		}
	}
	if code {
		text = "`" + text + "`"
	}
	if href != "" && href != text {
		text = "[" + text + "](" + href + ")"
	}
	return text
}

// plainText concatenates raw text of nodes (for code blocks).
func plainText(nodes []adfNode) string {
	var b strings.Builder
	for _, n := range nodes {
		if n.Type == "hardBreak" {
			b.WriteString("\n")
			continue
		}
		b.WriteString(n.Text)
		b.WriteString(plainText(n.Content))
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// markdown-ish text -> ADF (minimal)

var (
	fenceRe   = regexp.MustCompile("^\\s*```\\s*([A-Za-z0-9_+#.-]*)\\s*$")
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	bulletRe  = regexp.MustCompile(`^\s*[-*]\s+(.*)$`)
)

// TextToADF converts markdown-ish text to a minimal ADF document: blank-line
// separated paragraphs (single newlines become hard breaks), ``` fences become
// code blocks, "- " lines become bullet lists and "# " lines headings.
func TextToADF(s string) adfNode {
	doc := adfNode{Type: "doc", Version: 1}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var para []string
	var bullets []string
	flushPara := func() {
		if len(para) == 0 {
			return
		}
		var inl []adfNode
		for i, l := range para {
			if i > 0 {
				inl = append(inl, adfNode{Type: "hardBreak"})
			}
			if l != "" {
				inl = append(inl, adfNode{Type: "text", Text: l})
			}
		}
		doc.Content = append(doc.Content, adfNode{Type: "paragraph", Content: inl})
		para = nil
	}
	flushBullets := func() {
		if len(bullets) == 0 {
			return
		}
		list := adfNode{Type: "bulletList"}
		for _, item := range bullets {
			p := adfNode{Type: "paragraph"}
			if item != "" {
				p.Content = []adfNode{{Type: "text", Text: item}}
			}
			list.Content = append(list.Content, adfNode{Type: "listItem", Content: []adfNode{p}})
		}
		doc.Content = append(doc.Content, list)
		bullets = nil
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			flushPara()
			flushBullets()
			var code []string
			i++
			for ; i < len(lines); i++ {
				if strings.TrimSpace(lines[i]) == "```" {
					break
				}
				code = append(code, lines[i])
			}
			cb := adfNode{Type: "codeBlock"}
			if m[1] != "" {
				cb.Attrs = map[string]any{"language": m[1]}
			}
			if txt := strings.Join(code, "\n"); txt != "" {
				cb.Content = []adfNode{{Type: "text", Text: txt}}
			}
			doc.Content = append(doc.Content, cb)
			continue
		}
		if strings.TrimSpace(line) == "" {
			flushPara()
			flushBullets()
			continue
		}
		if m := bulletRe.FindStringSubmatch(line); m != nil {
			flushPara()
			bullets = append(bullets, m[1])
			continue
		}
		if m := headingRe.FindStringSubmatch(line); m != nil {
			flushPara()
			flushBullets()
			h := adfNode{Type: "heading", Attrs: map[string]any{"level": len(m[1])}}
			if m[2] != "" {
				h.Content = []adfNode{{Type: "text", Text: m[2]}}
			}
			doc.Content = append(doc.Content, h)
			continue
		}
		flushBullets()
		para = append(para, line)
	}
	flushPara()
	flushBullets()
	if len(doc.Content) == 0 {
		doc.Content = []adfNode{{Type: "paragraph"}}
	}
	return doc
}
