// Package site renders the kastl website: an HTML landing page plus the documentation of
// the kastl repository (docs/, .kastl/config.sample.yaml, .kastl/override.sample.yaml),
// read directly from the checkout and rewritten at render time so that its relative links
// work on the website.
package site

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Config describes one build.
type Config struct {
	// SrcDir holds templates/ and static/.
	SrcDir string
	// RepoDir is the root of the kastl checkout the docs, logos and release signers come from.
	RepoDir string
	// OutDir is replaced completely by every build.
	OutDir string
	// BaseURL is the public origin without trailing slash, used for canonical URLs and the
	// sitemap.
	BaseURL string
	// RepoURL is the kastl repository on GitHub. Relative links of the docs that do not point to
	// another page of the website lead to its files there.
	RepoURL string
	// RepoBranch is the branch those file links use.
	RepoBranch string
}

// DefaultConfig returns the configuration of the published website, relative to website/.
func DefaultConfig() Config {
	return Config{
		SrcDir:     "site",
		RepoDir:    "..",
		OutDir:     filepath.Join("build", "site"),
		BaseURL:    "https://kastl.dev",
		RepoURL:    "https://github.com/kastl-dev/kastl",
		RepoBranch: "master",
	}
}

// Doc is one documentation page, rendered from a file of the kastl repository.
type Doc struct {
	// Slug is the URL path segment below /docs/.
	Slug string
	// RepoPath is the file's path in the kastl repository. Relative links are resolved against
	// it, and links from other docs to it lead to this page.
	RepoPath string
	// Title and Intro head YAML docs (a sample file shown as one code block); Intro is
	// Markdown, its %s becomes a link to the file in the repository.
	Title, Intro string
	// Nav is the short title in the navigation.
	Nav string
	// Summary is shown on the docs overview.
	Summary string
}

// URL returns the page's path on the website.
func (d Doc) URL() string { return "/docs/" + d.Slug + "/" }

// Docs returns the documentation pages in navigation order.
func Docs() []Doc {
	return []Doc{
		{
			Slug:     "guide",
			RepoPath: "docs/guide.md",
			Nav:      "User guide",
			Summary:  "Projects, reviewing VM commits, the overview UI, Zed, remote access, Claude Code, Codex, network rules, local overrides and GPU passthrough.",
		},
		{
			Slug:     "config",
			RepoPath: ".kastl/config.sample.yaml",
			Title:    "Configuration reference",
			Intro: "Every option of `.kastl/config.yaml`, as in %s of the kastl repository. Only `name` is " +
				"required. Settings only the host may make belong into the [local override](/.kastl/override.sample.yaml).",
			Nav:     "Configuration",
			Summary: "Every option of .kastl/config.yaml with its default.",
		},
		{
			Slug:     "override",
			RepoPath: ".kastl/override.sample.yaml",
			Title:    "Local override reference",
			Intro: "Every option of the local override of a VM (`~/.config/kastl/vms/<vm-id>.yaml`, created by " +
				"`kastl config edit`), as in %s of the kastl repository. Nothing is required; it lives on your " +
				"computer only, so neither the VM nor a commit can change it. See the " +
				"[user guide](/docs/guide.md#local-override).",
			Nav:     "Local override",
			Summary: "Every option of the local override: resources, ports, host lists, credentials and host directories of one VM.",
		},
		{
			Slug:     "architecture",
			RepoPath: "docs/architecture.md",
			Nav:      "Architecture",
			Summary:  "How kastl works inside: daemon, guest agent, networking, repository copy, images, mounts, GPU passthrough and vendoring.",
		},
	}
}

// repoAssets returns the files of the kastl repository copied to the root of the website.
func repoAssets() []string {
	return []string{
		"docs/kastl-lockup-slogan-color.svg",
		"docs/kastl-lockup-slogan-color-on-dark.svg",
	}
}

// releaseSignersPath is the allowed-signers file of the release key, shown on the landing page.
const releaseSignersPath = "release-signers"

// repoInputs returns all files of the kastl repository a build reads.
func repoInputs() []string {
	files := []string{releaseSignersPath}
	for _, d := range Docs() {
		files = append(files, d.RepoPath)
	}
	return append(files, repoAssets()...)
}

// Heading is an entry of a page's table of contents.
type Heading struct {
	Level int
	ID    string
	Text  string
}

// Page is the data of one rendered HTML page.
type Page struct {
	// Path is the URL path, e.g. "/" or "/docs/guide/".
	Path        string
	Title       string
	Description string
	// Section marks the active navigation entry: "home", "docs" or a doc slug.
	Section string
	Body    template.HTML
	TOC     []Heading
	// Prev and Next are the neighbouring docs in navigation order (docs only; nil at the ends).
	Prev, Next *Doc
	// Source links to the page's source file in the kastl repository (docs only).
	Source string
	// Status is the HTTP status the page is meant for; 404 for the error page (not indexed).
	Status int

	Site *Site
}

// Site is the data shared by all pages.
type Site struct {
	Config
	Docs   []Doc
	Signer Signer
	Year   int
}

// Build renders the website into cfg.OutDir.
func Build(cfg Config) error {
	tmpl, err := parseTemplates(filepath.Join(cfg.SrcDir, "templates"))
	if err != nil {
		return err
	}
	signer, err := readSigner(filepath.Join(cfg.RepoDir, releaseSignersPath))
	if err != nil {
		return err
	}
	err = os.RemoveAll(cfg.OutDir)
	if err != nil {
		return fmt.Errorf("clear %s: %w", cfg.OutDir, err)
	}
	err = copyDir(filepath.Join(cfg.SrcDir, "static"), cfg.OutDir)
	if err != nil {
		return fmt.Errorf("copy static files: %w", err)
	}
	for _, a := range repoAssets() {
		data, err := os.ReadFile(filepath.Join(cfg.RepoDir, filepath.FromSlash(a)))
		if err != nil {
			return fmt.Errorf("read asset: %w", err)
		}
		err = writeFile(cfg.OutDir, path.Base(a), data)
		if err != nil {
			return err
		}
	}

	now := time.Now()
	s := &Site{Config: cfg, Docs: Docs(), Signer: signer, Year: now.Year()}

	pages := []*Page{
		{Path: "/", Title: "kastl – per-project development VMs", Section: "home",
			Description: "kastl runs every project in its own rootless Cloud Hypervisor VM. The repository lives in the VM as a git copy; results come back only through git fetch and a review before the merge."},
		{Path: "/docs/", Title: "Documentation", Section: "docs",
			Description: "The kastl documentation: user guide, configuration reference and architecture."},
		{Path: "/404.html", Title: "Page not found", Status: 404},
	}
	for i, d := range s.Docs {
		p, err := renderDoc(cfg, d)
		if err != nil {
			return fmt.Errorf("render %s: %w", d.RepoPath, err)
		}
		if i > 0 {
			p.Prev = &s.Docs[i-1]
		}
		if i+1 < len(s.Docs) {
			p.Next = &s.Docs[i+1]
		}
		pages = append(pages, p)
	}

	for _, p := range pages {
		p.Site = s
		var buf bytes.Buffer
		err = tmpl.ExecuteTemplate(&buf, templateFor(p), p)
		if err != nil {
			return fmt.Errorf("render %s: %w", p.Path, err)
		}
		err = writeFile(cfg.OutDir, outputFile(p.Path), buf.Bytes())
		if err != nil {
			return err
		}
	}

	err = writeFile(cfg.OutDir, "chroma.css", chromaCSS())
	if err != nil {
		return err
	}
	err = writeFile(cfg.OutDir, "sitemap.xml", sitemap(cfg.BaseURL, pages, now))
	if err != nil {
		return err
	}
	robots := "User-agent: *\nAllow: /\n\nSitemap: " + cfg.BaseURL + "/sitemap.xml\n"
	return writeFile(cfg.OutDir, "robots.txt", []byte(robots))
}

func templateFor(p *Page) string {
	switch {
	case p.Path == "/":
		return "index.html"
	case p.Path == "/docs/":
		return "docs.html"
	case p.Status == 404:
		return "404.html"
	default:
		return "doc.html"
	}
}

// outputFile maps a URL path to the file serving it.
func outputFile(urlPath string) string {
	if strings.HasSuffix(urlPath, "/") {
		return path.Join(urlPath, "index.html")[1:]
	}
	return urlPath[1:]
}

func parseTemplates(dir string) (*template.Template, error) {
	t := template.New("").Funcs(template.FuncMap{
		"highlight": highlight,
		"active": func(p *Page, section string) bool {
			return p.Section == section || (section == "docs" && p.Section != "home" && p.Section != "")
		},
	})
	t, err := t.ParseGlob(filepath.Join(dir, "*.html"))
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	return t, nil
}

func writeFile(root, name string, data []byte) error {
	p := filepath.Join(root, filepath.FromSlash(name))
	err := os.MkdirAll(filepath.Dir(p), 0o755)
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
}

func sitemap(baseURL string, pages []*Page, now time.Time) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, p := range pages {
		if p.Status == 404 {
			continue
		}
		fmt.Fprintf(&b, "  <url><loc>%s%s</loc><lastmod>%s</lastmod></url>\n",
			baseURL, p.Path, now.UTC().Format("2006-01-02"))
	}
	b.WriteString("</urlset>\n")
	return []byte(b.String())
}
