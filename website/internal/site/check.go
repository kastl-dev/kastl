package site

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/net/html"
)

// Check verifies that every internal link and resource reference of the built website in dir
// resolves to a file, and every fragment to an element ID of its target page. External links are
// not checked (no network access needed).
func Check(dir string) error {
	pages := map[string]*htmlInfo{} // URL path of the file → info
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := parseHTML(p)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		pages["/"+filepath.ToSlash(rel)] = info
		return nil
	})
	if err != nil {
		return err
	}

	var problems []string
	for file, info := range pages {
		// Pages are served at their directory URL; links resolve against it.
		base := file
		if path.Base(file) == "index.html" {
			base = path.Dir(file) + "/"
		}
		baseURL := &url.URL{Path: base}
		for _, ref := range info.refs {
			u, err := url.Parse(ref)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: invalid link %q", file, ref))
				continue
			}
			if u.Scheme != "" || u.Host != "" {
				continue
			}
			target := baseURL.ResolveReference(u)
			targetFile := target.Path
			if strings.HasSuffix(targetFile, "/") {
				targetFile += "index.html"
			}
			fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(targetFile)))
			if err == nil && fi.IsDir() {
				problems = append(problems, fmt.Sprintf("%s: link %q lacks the trailing slash", file, ref))
				continue
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: broken link %q", file, ref))
				continue
			}
			if u.Fragment == "" {
				continue
			}
			tp, ok := pages[targetFile]
			if !ok {
				continue // fragment into a non-HTML file
			}
			if !tp.ids[u.Fragment] {
				problems = append(problems, fmt.Sprintf("%s: link %q: no element with id %q in %s", file, ref, u.Fragment, targetFile))
			}
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("%d broken links:\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	return nil
}

type htmlInfo struct {
	ids  map[string]bool
	refs []string
}

func parseHTML(file string) (*htmlInfo, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	doc, err := html.Parse(f)
	if err != nil {
		return nil, err
	}
	info := &htmlInfo{ids: map[string]bool{}}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				switch {
				case a.Key == "id":
					info.ids[a.Val] = true
				case a.Key == "href" || a.Key == "src":
					info.refs = append(info.refs, a.Val)
				case a.Key == "srcset":
					for _, c := range strings.Split(a.Val, ",") {
						if fields := strings.Fields(c); len(fields) > 0 {
							info.refs = append(info.refs, fields[0])
						}
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return info, nil
}
