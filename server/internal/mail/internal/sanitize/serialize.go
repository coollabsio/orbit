package sanitize

import (
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/sanitize/html5"
)

// serializeChildren writes the children of node the way html5ever's `HtmlSerializer` does with the default
// options (scripting on): `"` is escaped only in attributes, `<` and `>` in both, U+00A0 as `&nbsp;`, the text of
// raw text elements unescaped, and void elements without an end tag or children. parentName is the local name
// of node when it is an HTML element, else "".
func serializeChildren(out *strings.Builder, node *html.Node, parentName string) {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		switch child.Type {
		case html.TextNode:
			switch parentName {
			case "style", "script", "xmp", "iframe", "noembed", "noframes", "plaintext", "noscript":
				out.WriteString(child.Data)
			default:
				writeEscaped(out, child.Data, false)
			}
		case html.CommentNode:
			out.WriteString("<!--")
			out.WriteString(child.Data)
			out.WriteString("-->")
		case html.DoctypeNode:
			out.WriteString("<!DOCTYPE ")
			out.WriteString(child.Data)
			out.WriteString(">")
		case html.ElementNode:
			serializeElement(out, child)
		}
	}
}

func serializeElement(out *strings.Builder, node *html.Node) {
	out.WriteByte('<')
	out.WriteString(node.Data)
	for _, attr := range node.Attr {
		out.WriteByte(' ')
		switch attr.Namespace {
		case "":
		case "xml":
			out.WriteString("xml:")
		case "xmlns":
			if attr.Key != "xmlns" {
				out.WriteString("xmlns:")
			}
		case "xlink":
			out.WriteString("xlink:")
		default:
			out.WriteString("unknown_namespace:")
		}
		out.WriteString(attr.Key)
		out.WriteString("=\"")
		writeEscaped(out, attr.Val, true)
		out.WriteByte('"')
	}
	out.WriteByte('>')
	name := ""
	if node.Namespace == nsHTML {
		name = node.Data
		if isVoid(name) {
			return
		}
	}
	serializeChildren(out, node, name)
	out.WriteString("</")
	out.WriteString(node.Data)
	out.WriteByte('>')
}

func isVoid(name string) bool {
	switch name {
	case "area", "base", "basefont", "bgsound", "br", "col", "embed", "frame", "hr", "img", "input", "keygen",
		"link", "meta", "param", "source", "track", "wbr":
		return true
	}
	return false
}

func writeEscaped(out *strings.Builder, text string, attribute bool) {
	start := 0
	for i := 0; i < len(text); i++ {
		var replacement string
		switch text[i] {
		case '&':
			replacement = "&amp;"
		case '<':
			replacement = "&lt;"
		case '>':
			replacement = "&gt;"
		case '"':
			if !attribute {
				continue
			}
			replacement = "&quot;"
		case 0xC2:
			if i+1 >= len(text) || text[i+1] != 0xA0 {
				continue
			}
			out.WriteString(text[start:i])
			out.WriteString("&nbsp;")
			i++
			start = i + 1
			continue
		default:
			continue
		}
		out.WriteString(text[start:i])
		out.WriteString(replacement)
		start = i + 1
	}
	out.WriteString(text[start:])
}
