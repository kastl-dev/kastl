package site

import (
	"strings"

	"github.com/yuin/goldmark/ast"
)

// calloutTitle returns the title shown for a GitHub alert marker ("> [!NOTE]" as the first line
// of a blockquote). GitHub renders the same syntax, so the docs read alike there.
func calloutTitle(marker string) (string, bool) {
	switch marker {
	case "NOTE":
		return "Note", true
	case "TIP":
		return "Tip", true
	case "IMPORTANT":
		return "Important", true
	case "WARNING":
		return "Warning", true
	case "CAUTION":
		return "Caution", true
	}
	return "", false
}

// takeCalloutMarker returns the marker ("NOTE", "WARNING", …) of a blockquote whose first line is
// an alert marker, and removes that line. ok is false for plain blockquotes, which stay unchanged.
func takeCalloutMarker(quote *ast.Blockquote, src []byte) (marker string, ok bool) {
	para, isPara := quote.FirstChild().(*ast.Paragraph)
	if !isPara {
		return "", false
	}
	// The marker may be split into several text nodes ("[", "!NOTE", "]"): collect the nodes of
	// the first line.
	var line strings.Builder
	var lineNodes []ast.Node
	endOfLine := false
	for c := para.FirstChild(); c != nil && !endOfLine; c = c.NextSibling() {
		text, isText := c.(*ast.Text)
		if !isText {
			return "", false
		}
		line.Write(text.Segment.Value(src))
		lineNodes = append(lineNodes, c)
		endOfLine = text.SoftLineBreak() || text.HardLineBreak()
	}
	first := strings.TrimSpace(line.String())
	if !strings.HasPrefix(first, "[!") || !strings.HasSuffix(first, "]") {
		return "", false
	}
	marker = strings.ToUpper(first[2 : len(first)-1])
	_, known := calloutTitle(marker)
	if !known {
		return "", false
	}
	for _, n := range lineNodes {
		para.RemoveChild(para, n)
	}
	if para.ChildCount() == 0 {
		quote.RemoveChild(quote, para)
	}
	return marker, true
}

// makeCallout turns an alert blockquote into a callout: classes for the styles and a title as its
// first paragraph.
func makeCallout(quote *ast.Blockquote, src []byte) {
	marker, ok := takeCalloutMarker(quote, src)
	if !ok {
		return
	}
	title, _ := calloutTitle(marker)
	quote.SetAttributeString("class", []byte("callout callout-"+strings.ToLower(marker)))
	heading := ast.NewParagraph()
	heading.SetAttributeString("class", []byte("callout-title"))
	heading.AppendChild(heading, ast.NewString([]byte(title)))
	if quote.FirstChild() == nil {
		quote.AppendChild(quote, heading)
		return
	}
	quote.InsertBefore(quote, quote.FirstChild(), heading)
}
