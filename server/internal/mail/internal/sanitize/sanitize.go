// Package sanitize sanitizes mail HTML. Its output is byte-identical to that of ammonia 4.2.4, the sanitizer of Orbit 0.5.1 (the golden files), for the configuration that Orbit's mail code uses.
// It parses with ./html5, a fork of golang.org/x/net/html (the HTML5 fragment algorithm with a `div` context, as
// html5ever does), walks the tree the way `ammonia::Builder::clean_dom` does, and serializes it the way html5ever's
// serializer does, so the output is byte-identical to ammonia's for the same configuration.
//
// Not ported, because no Orbit configuration uses them: `url_relative` other than PassThrough (relative URLs pass
// unchanged), `tag_attribute_values`, `id_prefix`, `allowed_classes`, `generic_attribute_prefixes`,
// `filter_style_properties` and keeping comments.
package sanitize

import (
	"maps"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/sanitize/html5"
	"golang.org/x/net/html/atom"
)

// AttributeFilter is ammonia's `attribute_filter`: it gets the element, the attribute and its value, and returns
// the value to keep, or false to remove the attribute.
type AttributeFilter func(element, attribute, value string) (string, bool)

// Builder is an `ammonia::Builder`. Sets are maps to true.
type Builder struct {
	Tags                  map[string]bool
	CleanContentTags      map[string]bool
	TagAttributes         map[string]map[string]bool
	SetTagAttributeValues map[string]map[string]string
	GenericAttributes     map[string]bool
	URLSchemes            map[string]bool
	AttributeFilter       AttributeFilter
	// LinkRel is added as `rel` to every `a`; empty adds nothing.
	LinkRel string
}

// Set builds a set from its members.
func Set(members ...string) map[string]bool {
	set := make(map[string]bool, len(members))
	for _, member := range members {
		set[member] = true
	}
	return set
}

// Default is `ammonia::Builder::default()`.
func Default() *Builder {
	return &Builder{
		Tags: Set("a", "abbr", "acronym", "area", "article", "aside", "b", "bdi",
			"bdo", "blockquote", "br", "caption", "center", "cite", "code",
			"col", "colgroup", "data", "dd", "del", "details", "dfn", "div",
			"dl", "dt", "em", "figcaption", "figure", "footer", "h1", "h2",
			"h3", "h4", "h5", "h6", "header", "hgroup", "hr", "i", "img",
			"ins", "kbd", "li", "map", "mark", "nav", "ol", "p", "pre",
			"q", "rp", "rt", "rtc", "ruby", "s", "samp", "small", "span",
			"strike", "strong", "sub", "summary", "sup", "table", "tbody",
			"td", "th", "thead", "time", "tr", "tt", "u", "ul", "var", "wbr"),
		CleanContentTags: Set("script", "style"),
		TagAttributes: map[string]map[string]bool{
			"a":          Set("href", "hreflang"),
			"bdo":        Set("dir"),
			"blockquote": Set("cite"),
			"col":        Set("align", "char", "charoff", "span"),
			"colgroup":   Set("align", "char", "charoff", "span"),
			"del":        Set("cite", "datetime"),
			"hr":         Set("align", "size", "width"),
			"img":        Set("align", "alt", "height", "src", "width"),
			"ins":        Set("cite", "datetime"),
			"ol":         Set("start"),
			"q":          Set("cite"),
			"table":      Set("align", "char", "charoff", "summary"),
			"tbody":      Set("align", "char", "charoff"),
			"td":         Set("align", "char", "charoff", "colspan", "headers", "rowspan"),
			"tfoot":      Set("align", "char", "charoff"),
			"th":         Set("align", "char", "charoff", "colspan", "headers", "rowspan", "scope"),
			"thead":      Set("align", "char", "charoff"),
			"tr":         Set("align", "char", "charoff"),
		},
		SetTagAttributeValues: map[string]map[string]string{},
		GenericAttributes:     Set("lang", "title"),
		URLSchemes: Set("bitcoin", "ftp", "ftps", "geo", "http", "https", "im", "irc", "ircs", "magnet", "mailto",
			"mms", "mx", "news", "nntp", "openpgp4fpr", "sip", "sms", "smsto", "ssh", "tel", "url", "webcal",
			"wtai", "xmpp"),
		LinkRel: "noopener noreferrer",
	}
}

// Empty is `ammonia::Builder::empty()`: the defaults without any allowed tag.
func Empty() *Builder {
	b := Default()
	b.Tags = map[string]bool{}
	return b
}

// AddTags is `add_tags`.
func (b *Builder) AddTags(tags ...string) *Builder {
	for _, tag := range tags {
		b.Tags[tag] = true
	}
	return b
}

// RmTags is `rm_tags`.
func (b *Builder) RmTags(tags ...string) *Builder {
	for _, tag := range tags {
		delete(b.Tags, tag)
	}
	return b
}

// AddTagAttributes is `add_tag_attributes`.
func (b *Builder) AddTagAttributes(tag string, attributes ...string) *Builder {
	if b.TagAttributes[tag] == nil {
		b.TagAttributes[tag] = map[string]bool{}
	}
	for _, attribute := range attributes {
		b.TagAttributes[tag][attribute] = true
	}
	return b
}

// SetTagAttributeValue is `set_tag_attribute_value`.
func (b *Builder) SetTagAttributeValue(tag, attribute, value string) *Builder {
	if b.SetTagAttributeValues[tag] == nil {
		b.SetTagAttributeValues[tag] = map[string]string{}
	}
	b.SetTagAttributeValues[tag][attribute] = value
	return b
}

// AddURLSchemes is `add_url_schemes`.
func (b *Builder) AddURLSchemes(schemes ...string) *Builder {
	for _, scheme := range schemes {
		b.URLSchemes[scheme] = true
	}
	return b
}

const (
	nsHTML   = ""
	nsSVG    = "svg"
	nsMathML = "math"
)

// pending is a node waiting on the walk stack with the parent it goes under.
type pending struct {
	node, parent *html.Node
}

// Clean sanitizes an HTML fragment (`Builder::clean(src).to_string()`).
func (b *Builder) Clean(src string) string {
	b.check()
	// html5ever's tokenizer drops a byte order mark at the start.
	src = strings.TrimPrefix(src, "\ufeff")
	root := &html.Node{Type: html.ElementNode, Data: "html", DataAtom: atom.Html}
	nodes, err := html.ParseFragment(strings.NewReader(src), &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div})
	if err != nil {
		return "" // a strings.Reader never fails
	}
	for _, node := range nodes {
		root.AppendChild(node)
	}
	ids := idTags(root)

	// clean_dom: the stack holds the nodes to clean; a node that passes is appended to its new parent, the children
	// of a node that does not pass go to that node's parent.
	stack := takeChildren(root, root)
	reverse(stack)
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		node, parent := item.node, item.parent
		pass := b.cleanChild(node)
		b.adjustNodeAttributes(node, parent, ids)
		if b.cleanNodeContent(node) || !checkExpectedNamespace(parent, node) {
			continue
		}
		newParent := parent
		if pass {
			parent.AppendChild(node)
			newParent = node
		}
		children := takeChildren(node, newParent)
		reverse(children)
		stack = append(stack, children...)
	}
	var out strings.Builder
	serializeChildren(&out, root, "")
	return out.String()
}

// check panics on the configurations ammonia refuses.
func (b *Builder) check() {
	if b.LinkRel != "" && (b.GenericAttributes["rel"] || b.TagAttributes["a"]["rel"]) {
		panic("sanitize: rel is set by LinkRel and allowed as an attribute")
	}
	for tag := range b.CleanContentTags {
		if b.Tags[tag] || b.TagAttributes[tag] != nil {
			panic("sanitize: `" + tag + "` appears in CleanContentTags and in Tags or TagAttributes")
		}
	}
}

// takeChildren detaches the children of node. html5ever keeps the content of a `template` outside the children,
// where ammonia never looks, so it is dropped here.
func takeChildren(node, parent *html.Node) []pending {
	var children []pending
	for child := node.FirstChild; child != nil; {
		next := child.NextSibling
		node.RemoveChild(child)
		children = append(children, pending{child, parent})
		child = next
	}
	if node.Type == html.ElementNode && node.Namespace == nsHTML && node.Data == "template" {
		return nil
	}
	return children
}

func reverse(items []pending) {
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
}

// idTags maps each `id` to the tag of its element, or "" when the id is not unique (ammonia's
// `id_to_tag_name_map`, used for SVG animation targets).
func idTags(root *html.Node) map[string]string {
	ids := map[string]string{}
	seen := map[string]bool{}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode {
			for _, attr := range node.Attr {
				if attr.Key == "id" {
					if seen[attr.Val] {
						ids[attr.Val] = ""
					} else {
						seen[attr.Val] = true
						ids[attr.Val] = node.Data
					}
				}
			}
		}
		if node.Type == html.ElementNode && node.Namespace == nsHTML && node.Data == "template" {
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return ids
}

// cleanChild removes the attributes that are not allowed and reports whether the node stays (`clean_child`).
func (b *Builder) cleanChild(node *html.Node) bool {
	switch node.Type {
	case html.TextNode:
		return true
	case html.ElementNode:
	default: // comments are stripped; doctypes and the rest never stay
		return false
	}
	if !b.Tags[node.Data] {
		return false
	}
	kept := node.Attr[:0]
	for _, attr := range node.Attr {
		if b.allowAttribute(node.Data, attr.Key, attr.Val) {
			kept = append(kept, attr)
		}
	}
	node.Attr = kept
	// SVG animation elements are never in an Orbit tag list, so their extra check is not ported.
	return true
}

func (b *Builder) allowAttribute(tag, name, value string) bool {
	if !(b.GenericAttributes[name] || b.TagAttributes[tag][name]) {
		return false
	}
	if isURLAttr(tag, name) {
		scheme, status := parseURL(value)
		switch status {
		case urlAbsolute:
			return b.URLSchemes[scheme]
		case urlRelative:
			return true
		default:
			return false
		}
	}
	return true
}

// adjustNodeAttributes is `adjust_node_attributes`: set values, `rel` on links, then the attribute filter.
func (b *Builder) adjustNodeAttributes(node, parent *html.Node, ids map[string]string) {
	if node.Type != html.ElementNode {
		return
	}
	if set := b.SetTagAttributeValues[node.Data]; set != nil {
		for _, name := range slices.Sorted(maps.Keys(set)) {
			if i := attrIndex(node.Attr, name); i >= 0 {
				node.Attr[i].Val = set[name]
			} else {
				node.Attr = append(node.Attr, html.Attribute{Key: name, Val: set[name]})
			}
		}
	}
	if b.LinkRel != "" && node.Data == "a" {
		node.Attr = append(node.Attr, html.Attribute{Key: "rel", Val: b.LinkRel})
	}
	if b.AttributeFilter == nil {
		return
	}
	var drop []int
	for i, attr := range node.Attr {
		if value, ok := b.AttributeFilter(node.Data, attr.Key, attr.Val); ok {
			node.Attr[i].Val = value
		} else {
			drop = append(drop, i)
		}
	}
	for i := len(drop) - 1; i >= 0; i-- {
		node.Attr = swapRemove(node.Attr, drop[i])
	}
	if node.Namespace == nsSVG && isSVGAnimation(node.Data) {
		b.filterAnimation(node, parent, ids)
	}
}

// filterAnimation runs the attribute filter over the values an SVG animation would set on its target, as
// ammonia does. Such an element never stays in the output, so only the filter's side effects matter.
func (b *Builder) filterAnimation(node, parent *html.Node, ids map[string]string) {
	nameAt := attrIndex(node.Attr, "attributeName")
	if nameAt < 0 {
		return
	}
	name := node.Attr[nameAt].Val
	target := ""
	if hrefAt := attrIndex(node.Attr, "href"); hrefAt >= 0 {
		if href := node.Attr[hrefAt].Val; strings.HasPrefix(href, "#") {
			target = ids[href[1:]]
		}
	} else if parent.Type == html.ElementNode {
		target = parent.Data
	}
	if target == "" {
		return
	}
	if valuesAt := attrIndex(node.Attr, "values"); valuesAt >= 0 {
		for _, value := range strings.Split(node.Attr[valuesAt].Val, ";") {
			b.AttributeFilter(target, name, value)
		}
	}
	for _, attr := range node.Attr {
		if attr.Key == "from" || attr.Key == "to" {
			b.AttributeFilter(target, name, attr.Val)
		}
	}
}

func attrIndex(attrs []html.Attribute, key string) int {
	for i, attr := range attrs {
		if attr.Key == key {
			return i
		}
	}
	return -1
}

// swapRemove removes an attribute: the last attribute takes the place of the removed one.
func swapRemove(attrs []html.Attribute, i int) []html.Attribute {
	last := len(attrs) - 1
	attrs[i] = attrs[last]
	return attrs[:last]
}

func (b *Builder) cleanNodeContent(node *html.Node) bool {
	return node.Type == html.ElementNode && b.CleanContentTags[node.Data]
}

// isURLAttr is ammonia's `is_url_attr`.
func isURLAttr(element, attr string) bool {
	animation := isSVGAnimation(element)
	return !animation && attr == "href" ||
		!animation && attr == "xlink:href" ||
		attr == "src" ||
		element == "form" && attr == "action" ||
		element == "object" && attr == "data" ||
		(element == "button" || element == "input") && attr == "formaction" ||
		element == "a" && attr == "ping" ||
		element == "video" && attr == "poster"
}

func isSVGAnimation(element string) bool {
	switch element {
	case "animate", "animateMotion", "animateTransform", "set", "animateColor":
		return true
	}
	return false
}

func isHTMLTag(element string) bool {
	switch element {
	case "title", "style", "font", "a", "script", "span":
		return true
	}
	return !svgTags[element] && !mathMLTags[element]
}

// checkExpectedNamespace is ammonia's `check_expected_namespace`: it refuses an element that changes namespace
// where the HTML parser would not, so the serialized output cannot be reparsed into a different tree.
func checkExpectedNamespace(parent, child *html.Node) bool {
	if parent.Type != html.ElementNode || child.Type != html.ElementNode {
		return true
	}
	pns, cns := parent.Namespace, child.Namespace
	switch {
	case pns == nsHTML && cns == nsSVG:
		return child.Data == "svg"
	case pns == nsHTML && cns == nsMathML:
		return child.Data == "math"
	case pns == nsMathML && cns != nsMathML:
		if parent.Data == "annotation-xml" {
			encodings := 0
			htmlEncodings := true
			for _, attr := range parent.Attr {
				if attr.Namespace == "" && attr.Key == "encoding" {
					encodings++
					if attr.Val != "text/html" && attr.Val != "application/xhtml+xml" {
						htmlEncodings = false
					}
				}
			}
			if cns == nsHTML && htmlEncodings {
				return isHTMLTag(child.Data) && encodings == 1
			}
			return child.Data == "svg" && cns == nsSVG
		}
		switch parent.Data {
		case "mi", "mo", "mn", "ms", "mtext":
			return cns != nsHTML || isHTMLTag(child.Data)
		}
		return false
	case pns == nsSVG && cns != nsSVG:
		return parent.Data == "foreignObject" && (cns != nsHTML || isHTMLTag(child.Data))
	case cns == nsSVG:
		return svgTags[child.Data]
	case cns == nsMathML:
		return mathMLTags[child.Data]
	case cns == nsHTML:
		return isHTMLTag(child.Data)
	}
	return pns == cns
}
