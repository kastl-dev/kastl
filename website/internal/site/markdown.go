package site

import (
	"bytes"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Code is highlighted with CSS classes; chroma.css holds both color schemes.
const (
	lightStyle = "github"
	darkStyle  = "github-dark"
)

func newMarkdown(t *docTransformer) goldmark.Markdown {
	return goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
			highlighting.NewHighlighting(
				highlighting.WithStyle(lightStyle),
				highlighting.WithFormatOptions(chromahtml.WithClasses(true)),
			),
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
			parser.WithASTTransformers(util.Prioritized(t, 100)),
		),
	)
}

func renderDoc(cfg Config, d Doc) (*Page, error) {
	src, err := os.ReadFile(filepath.Join(cfg.RepoDir, filepath.FromSlash(d.RepoPath)))
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(d.RepoPath, ".yaml") {
		src = yamlDoc(cfg, d, src)
	}

	t := &docTransformer{cfg: cfg, doc: d}
	md := newMarkdown(t)
	root := md.Parser().Parse(text.NewReader(src))
	if len(t.missing) > 0 {
		return nil, fmt.Errorf("links to files missing in the repository: %s", strings.Join(t.missing, ", "))
	}
	var body bytes.Buffer
	err = md.Renderer().Render(&body, src, root)
	if err != nil {
		return nil, err
	}

	p := &Page{
		Path:    d.URL(),
		Title:   d.Nav,
		Section: d.Slug,
		Body:    template.HTML(body.String()),
		Source:  fmt.Sprintf("%s/blob/%s/%s", cfg.RepoURL, cfg.RepoBranch, d.RepoPath),
	}
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Heading:
			t := nodeText(n, src)
			if n.Level == 1 && p.Title == d.Nav {
				p.Title = t
			}
			if n.Level == 2 || n.Level == 3 {
				id, _ := n.AttributeString("id")
				idb, _ := id.([]byte)
				p.TOC = append(p.TOC, Heading{Level: n.Level, ID: string(idb), Text: t})
			}
			return ast.WalkSkipChildren, nil
		case *ast.Blockquote:
			return ast.WalkSkipChildren, nil // callouts and quotes do not describe the page
		case *ast.Paragraph:
			if p.Description == "" {
				p.Description = summarize(nodeText(n, src), 160)
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	if p.Description == "" {
		p.Description = d.Summary
	}
	return p, nil
}

// yamlDoc wraps a sample file into a Markdown page headed by the doc's title and intro.
func yamlDoc(cfg Config, d Doc, src []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# %s\n\n", d.Title)
	source := fmt.Sprintf("[`%s`](%s/blob/%s/%s)", d.RepoPath, cfg.RepoURL, cfg.RepoBranch, d.RepoPath)
	fmt.Fprintf(&b, d.Intro+"\n\n", source)
	b.WriteString("```yaml\n")
	b.Write(bytes.TrimRight(src, "\n"))
	b.WriteString("\n```\n")
	return b.Bytes()
}

// docTransformer rewrites relative links of a doc for the website and adds anchor links to
// headings.
type docTransformer struct {
	cfg Config
	doc Doc
	// missing collects the repository paths of links whose file does not exist in cfg.RepoDir.
	missing []string
}

func (t *docTransformer) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	var headings []*ast.Heading
	var quotes []*ast.Blockquote
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Link:
			n.Destination = []byte(t.rewrite(string(n.Destination)))
		case *ast.Image:
			n.Destination = []byte(t.rewriteRaw(string(n.Destination)))
		case *ast.Heading:
			headings = append(headings, n)
		case *ast.Blockquote:
			quotes = append(quotes, n)
		}
		return ast.WalkContinue, nil
	})
	// Changed after the walk: makeCallout removes and inserts nodes.
	for _, q := range quotes {
		makeCallout(q, reader.Source())
	}
	for _, h := range headings {
		id, ok := h.AttributeString("id")
		idb, _ := id.([]byte)
		if !ok || h.Level < 2 || len(idb) == 0 {
			continue
		}
		a := ast.NewLink()
		a.Destination = []byte("#" + string(idb))
		a.SetAttributeString("class", []byte("anchor"))
		a.SetAttributeString("aria-label", []byte("Link to this section"))
		a.AppendChild(a, ast.NewString([]byte("#")))
		h.AppendChild(h, a)
	}
}

// resolve returns the kastl repository path a relative link of the doc points to, and the
// fragment. ok is false for absolute URLs, fragment-only links and paths outside the repository.
func (t *docTransformer) resolve(dest string) (repoPath, frag string, ok bool) {
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "" {
		return "", "", false
	}
	p := u.Path
	if strings.HasPrefix(p, "/") {
		p = p[1:] // repository-absolute, as on GitHub
	} else {
		p = path.Join(path.Dir(t.doc.RepoPath), p)
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", "", false
	}
	if u.Fragment != "" {
		frag = "#" + u.Fragment
	}
	return p, frag, true
}

// rewrite maps links to files that are pages of the website to those pages, all other relative
// links to the file on GitHub.
func (t *docTransformer) rewrite(dest string) string {
	p, frag, ok := t.resolve(dest)
	if !ok {
		return dest
	}
	for _, d := range Docs() {
		if d.RepoPath == p {
			return d.URL() + frag
		}
	}
	t.checkExists(p)
	kind := "blob"
	if strings.HasSuffix(dest, "/") {
		kind = "tree"
	}
	return fmt.Sprintf("%s/%s/%s/%s%s", t.cfg.RepoURL, kind, t.cfg.RepoBranch, strings.TrimSuffix(p, "/"), frag)
}

// rewriteRaw maps relative image sources to the raw file on GitHub.
func (t *docTransformer) rewriteRaw(dest string) string {
	p, _, ok := t.resolve(dest)
	if !ok {
		return dest
	}
	t.checkExists(p)
	return fmt.Sprintf("%s/raw/%s/%s", t.cfg.RepoURL, t.cfg.RepoBranch, p)
}

// nodeText returns the plain text of an inline subtree.
func nodeText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch c := c.(type) {
		case *ast.Text:
			b.Write(c.Segment.Value(src))
			if c.SoftLineBreak() || c.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(c.Value)
		case *ast.Link:
			if c.Attributes() != nil {
				if cls, ok := c.AttributeString("class"); ok && string(cls.([]byte)) == "anchor" {
					return ast.WalkSkipChildren, nil
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

func summarize(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	cut := strings.LastIndexByte(s[:max], ' ')
	if cut < max/2 {
		cut = max
	}
	return strings.TrimRight(s[:cut], ",;:") + "…"
}

// highlight renders a code block for the templates.
func highlight(lang, code string) (template.HTML, error) {
	lexer := lexers.Get(lang)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	it, err := chroma.Coalesce(lexer).Tokenise(nil, strings.Trim(code, "\n")+"\n")
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	err = chromahtml.New(chromahtml.WithClasses(true)).Format(&b, styles.Get(lightStyle), it)
	if err != nil {
		return "", err
	}
	return template.HTML(b.String()), nil
}

func chromaCSS() []byte {
	f := chromahtml.New(chromahtml.WithClasses(true))
	var b bytes.Buffer
	// Each style only in its scheme: tokens one style leaves unstyled must not keep the other's
	// colors (github-dark has no punctuation color, github's is near black).
	b.WriteString("/* Generated by the site build from chroma's styles. */\n")
	b.WriteString("@media not (prefers-color-scheme: dark) {\n")
	_ = f.WriteCSS(&b, styles.Get(lightStyle))
	b.WriteString("}\n@media (prefers-color-scheme: dark) {\n")
	_ = f.WriteCSS(&b, styles.Get(darkStyle))
	b.WriteString("}\n")
	return b.Bytes()
}

// checkExists records p as missing if the repository has no such file or directory.
func (t *docTransformer) checkExists(p string) {
	_, err := os.Stat(filepath.Join(t.cfg.RepoDir, filepath.FromSlash(p)))
	if err != nil {
		t.missing = append(t.missing, p)
	}
}
