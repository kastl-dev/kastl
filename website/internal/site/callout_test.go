package site

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark/text"
)

func renderMarkdown(t *testing.T, src string) string {
	t.Helper()
	md := newMarkdown(&docTransformer{cfg: testConfig(t), doc: Docs()[0]})
	root := md.Parser().Parse(text.NewReader([]byte(src)))
	var out bytes.Buffer
	require.NoError(t, md.Renderer().Render(&out, []byte(src), root))
	return out.String()
}

func TestCallouts(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "marker on its own line",
			src:  "> [!WARNING]\n> Keep **this** in mind.\n",
			want: "<blockquote class=\"callout callout-warning\"><p class=\"callout-title\">Warning</p>\n<p>Keep <strong>this</strong> in mind.</p>\n</blockquote>\n",
		},
		{
			name: "marker in its own paragraph",
			src:  "> [!NOTE]\n>\n> First.\n>\n> Second.\n",
			want: "<blockquote class=\"callout callout-note\"><p class=\"callout-title\">Note</p>\n<p>First.</p>\n<p>Second.</p>\n</blockquote>\n",
		},
		{
			name: "lower case marker",
			src:  "> [!tip]\n> Shorter.\n",
			want: "<blockquote class=\"callout callout-tip\"><p class=\"callout-title\">Tip</p>\n<p>Shorter.</p>\n</blockquote>\n",
		},
		{
			name: "marker only",
			src:  "> [!CAUTION]\n",
			want: "<blockquote class=\"callout callout-caution\"><p class=\"callout-title\">Caution</p>\n</blockquote>\n",
		},
		{
			name: "unknown marker stays a quote",
			src:  "> [!DANGER]\n> Text.\n",
			want: "<blockquote>\n<p>[!DANGER]\nText.</p>\n</blockquote>\n",
		},
		{
			name: "marker not at the start stays a quote",
			src:  "> Text [!NOTE]\n",
			want: "<blockquote>\n<p>Text [!NOTE]</p>\n</blockquote>\n",
		},
		{
			name: "link on the first line stays a quote",
			src:  "> [!NOTE](https://example.com)\n",
			want: "<blockquote>\n<p><a href=\"https://example.com\">!NOTE</a></p>\n</blockquote>\n",
		},
		{
			name: "code block first stays a quote",
			src:  ">     [!NOTE]\n",
			want: "<blockquote>\n<pre><code>[!NOTE]\n</code></pre>\n</blockquote>\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, renderMarkdown(t, c.src))
		})
	}
}
