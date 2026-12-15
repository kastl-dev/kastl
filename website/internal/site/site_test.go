package site

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testConfig builds from the real templates and the kastl checkout around website/.
func testConfig(t *testing.T) Config {
	cfg := DefaultConfig()
	cfg.SrcDir = filepath.Join("..", "..", "site")
	cfg.RepoDir = filepath.Join("..", "..", "..")
	cfg.OutDir = t.TempDir()
	return cfg
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
}

func TestRewrite(t *testing.T) {
	cfg := testConfig(t)
	tr := &docTransformer{cfg: cfg, doc: Docs()[0]} // docs/guide.md
	cases := map[string]string{
		"architecture.md":                         "/docs/architecture/",
		"architecture.md#vendoring-and-embedding": "/docs/architecture/#vendoring-and-embedding",
		"../.kastl/config.sample.yaml":            "/docs/config/",
		"../.kastl/override.sample.yaml":          "/docs/override/",
		"/docs/guide.md#local-override":           "/docs/guide/#local-override",
		"../README.md":                            "https://github.com/kastl-dev/kastl/blob/master/README.md",
		"../CLAUDE.md#security-model":             "https://github.com/kastl-dev/kastl/blob/master/CLAUDE.md#security-model",
		"../examples/pytorch-cuda/":               "https://github.com/kastl-dev/kastl/tree/master/examples/pytorch-cuda",
		"#backups":                                "#backups",
		"https://example.com/a.md":                "https://example.com/a.md",
		"mailto:someone@example.com":              "mailto:someone@example.com",
		"../../outside.md":                        "../../outside.md",
	}
	for in, want := range cases {
		assert.Equal(t, want, tr.rewrite(in), "rewrite(%q)", in)
	}
	assert.Empty(t, tr.missing)

	tr.rewrite("../no-such-file.md")
	assert.Equal(t, []string{"no-such-file.md"}, tr.missing)
}

func TestBuild(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, Build(cfg))
	require.NoError(t, Check(cfg.OutDir))

	for _, f := range []string{"index.html", "404.html", "docs/index.html", "docs/guide/index.html",
		"docs/config/index.html", "docs/override/index.html", "docs/architecture/index.html", "chroma.css", "sitemap.xml",
		"robots.txt", "CNAME", "favicon.svg", "kastl-lockup-slogan-color.svg",
		"kastl-lockup-slogan-color-on-dark.svg"} {
		assert.FileExists(t, filepath.Join(cfg.OutDir, f))
	}

	guide, err := os.ReadFile(filepath.Join(cfg.OutDir, "docs", "guide", "index.html"))
	require.NoError(t, err)
	assert.Contains(t, string(guide), "<title>kastl user guide – kastl</title>")
	assert.Contains(t, string(guide), `<li class="toc-l2"><a href="#local-override">Local override</a></li>`)
	assert.Contains(t, string(guide), `class="chroma"`)
	// The first doc links only forward, the last only back.
	assert.Contains(t, string(guide), `href="/docs/config/" rel="next"`)
	assert.NotContains(t, string(guide), `rel="prev"`)
	architecture, err := os.ReadFile(filepath.Join(cfg.OutDir, "docs", "architecture", "index.html"))
	require.NoError(t, err)
	assert.Contains(t, string(architecture), `href="/docs/override/" rel="prev"`)
	assert.NotContains(t, string(architecture), `rel="next"`)
	override, err := os.ReadFile(filepath.Join(cfg.OutDir, "docs", "override", "index.html"))
	require.NoError(t, err)
	assert.Contains(t, string(override), "<title>Local override reference – kastl</title>")

	// The install instructions show the key of release-signers.
	signers, err := os.ReadFile(filepath.Join(cfg.RepoDir, releaseSignersPath))
	require.NoError(t, err)
	index, err := os.ReadFile(filepath.Join(cfg.OutDir, "index.html"))
	require.NoError(t, err)
	key := strings.Fields(string(signers))[2]
	assert.Contains(t, string(index), key)
	assert.Contains(t, string(index), "SHA256:")

	sitemap, err := os.ReadFile(filepath.Join(cfg.OutDir, "sitemap.xml"))
	require.NoError(t, err)
	assert.NotContains(t, string(sitemap), "404")
}

func TestBuildRefusesLinksToMissingFiles(t *testing.T) {
	cfg := testConfig(t)
	repo := t.TempDir()
	files := map[string]string{releaseSignersPath: "kastl-release ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBujRfshC2pp2xHseOMsJYuCVeag3UPwISUob9e84JbM\n"}
	for _, f := range repoInputs() {
		if _, ok := files[f]; !ok {
			files[f] = "# Title\n"
		}
	}
	files["docs/guide.md"] = "# Guide\n\nSee [the gone file](../gone.md).\n"
	writeFiles(t, repo, files)
	cfg.RepoDir = repo

	err := Build(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gone.md")
}

func TestReadSigner(t *testing.T) {
	dir := t.TempDir()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBujRfshC2pp2xHseOMsJYuCVeag3UPwISUob9e84JbM"
	cases := []struct {
		name, content, err string
	}{
		{name: "valid", content: "# comment\n\nkastl-release " + key + "\n"},
		{name: "empty", content: "# nothing\n", err: "0 keys"},
		{name: "two keys", content: "a " + key + "\nb " + key + "\n", err: "2 keys"},
		{name: "options", content: `kastl-release namespaces="file" ` + key + "\n", err: "options"},
		{name: "no key", content: "kastl-release\n", err: "no key"},
		{name: "invalid key", content: "kastl-release ssh-ed25519 nope\n", err: "release signers"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := filepath.Join(dir, c.name)
			require.NoError(t, os.WriteFile(f, []byte(c.content), 0o644))
			s, err := readSigner(f)
			if c.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "kastl-release "+key, s.Line)
			assert.Equal(t, "kastl-release", s.Principal)
			// The fingerprint the kastl README pins for this key.
			assert.Equal(t, "SHA256:p4h61dytz4gZ13wKtlb2h5eCefpq2KPhXQH5ellJLJs", s.Fingerprint)
		})
	}
	_, err := readSigner(filepath.Join(dir, "missing"))
	assert.Error(t, err)
}

func TestCheckFindsBrokenLinks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"index.html": `<a href="/docs/">ok</a><a href="/docs/#a">ok</a><a href="https://x.org/missing">external</a>
			<a href="/missing/">missing</a><a href="/docs/#nope">bad anchor</a><a href="/docs">no slash</a><img src="logo.svg">`,
		"docs/index.html": `<h2 id="a">A</h2><a href="../#top">bad anchor</a><a href="#a">ok</a>`,
	})

	err := Check(dir)
	require.Error(t, err)
	for _, want := range []string{`"/missing/"`, `"/docs/#nope"`, `"/docs" lacks the trailing slash`, `"logo.svg"`, `"../#top"`} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Equal(t, 5, strings.Count(err.Error(), "\n  "), "number of problems in:\n%v", err)
}

func TestSummarize(t *testing.T) {
	assert.Equal(t, "short text here", summarize("short  text\nhere", 160))
	got := summarize(strings.Repeat("word ", 50), 30)
	assert.LessOrEqual(t, len(got), 30+len("…"))
	assert.True(t, strings.HasSuffix(got, "word…"), got)
}
