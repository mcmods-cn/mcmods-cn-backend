package httpapi

import (
	"encoding/xml"
	"net/url"
	"strings"
	"unicode"
)

func providerMarkdownURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(raw, "<>\\") || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	return strings.NewReplacer("(", "%28", ")", "%29", " ", "%20", "\"", "%22").Replace(u.String())
}

var providerMarkdownEscape = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "*", "\\*", "_", "\\_", "`", "\\`", "#", "\\#", "!", "\\!", "&", "&amp;")

func htmlToMarkdown(value string) string {
	parser := xml.NewDecoder(strings.NewReader(value))
	parser.Strict = false
	parser.AutoClose = xml.HTMLAutoClose
	parser.Entity = xml.HTMLEntity
	var out strings.Builder
	type frame struct {
		suffix       string
		hidden, code bool
	}
	var stack []frame
	skip, code := 0, 0
	for {
		token, err := parser.Token()
		if err != nil {
			break
		}
		switch node := token.(type) {
		case xml.StartElement:
			if len(stack) >= 128 {
				return strings.TrimSpace(out.String())
			}
			var current frame
			tag := strings.ToLower(node.Name.Local)
			attr := func(name string) string {
				for _, a := range node.Attr {
					if strings.EqualFold(a.Name.Local, name) {
						return a.Value
					}
				}
				return ""
			}
			if skip == 0 {
				switch tag {
				case "script", "style", "svg", "template", "iframe", "object", "embed", "noscript", "head":
					skip++
					current.hidden = true
				case "h1", "h2", "h3", "h4", "h5", "h6":
					out.WriteString("\n\n" + strings.Repeat("#", int(tag[1]-'0')) + " ")
					current.suffix = "\n\n"
				case "p", "div", "section", "ul", "ol", "article", "br", "hr":
					out.WriteString("\n\n")
					current.suffix = "\n\n"
				case "li":
					out.WriteString("\n- ")
					current.suffix = "\n"
				case "pre":
					out.WriteString("\n\n```\n")
					current.suffix = "\n```\n\n"
					current.code = true
					code++
				case "code":
					if code == 0 {
						out.WriteString("`")
						current.suffix = "`"
						current.code = true
						code++
					}
				case "strong", "b":
					out.WriteString("**")
					current.suffix = "**"
				case "i", "em":
					out.WriteString("*")
					current.suffix = "*"
				case "a":
					if target := providerMarkdownURL(attr("href")); target != "" {
						out.WriteString("[")
						current.suffix = "](" + target + ")"
					}
				case "img":
					if target := providerMarkdownURL(attr("src")); target != "" {
						out.WriteString("![" + providerMarkdownEscape.Replace(strings.Join(strings.Fields(attr("alt")), " ")) + "](" + target + ")")
					}
				}
			}
			stack = append(stack, current)
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			current := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if current.hidden {
				skip--
			}
			if current.code {
				code--
			}
			out.WriteString(current.suffix)
		case xml.CharData:
			if skip > 0 {
				continue
			}
			text := string(node)
			if code > 0 {
				out.WriteString(strings.ReplaceAll(text, "`", "&#96;"))
				continue
			}
			if strings.TrimSpace(text) == "" {
				if !strings.ContainsAny(text, "\r\n") {
					out.WriteString(" ")
				}
				continue
			}
			out.WriteString(providerMarkdownEscape.Replace(strings.NewReplacer("\n", " ", "\r", "").Replace(text)))
		}
	}
	return strings.TrimSpace(repeatedBlankLinePattern.ReplaceAllString(out.String(), "\n\n"))
}
