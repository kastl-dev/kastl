// Package tests loads the built website in headless Chromium (chromedp): every page in desktop and
// mobile size, light and dark, without script errors, failed requests, broken images or
// horizontal overflow. Chromium is taken from CHROME_BIN or PATH; without it the tests skip.
package tests

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/website/internal/site"
)

const notFoundPath = "/no-such-page/"

func chrome(t *testing.T) string {
	if p := os.Getenv("CHROME_BIN"); p != "" {
		return p
	}
	for _, name := range []string{"chromium-browser", "chromium", "google-chrome", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("no Chromium found (set CHROME_BIN)")
	return ""
}

func TestPages(t *testing.T) {
	bin := chrome(t)

	cfg := site.DefaultConfig()
	cfg.SrcDir = filepath.Join("..", "site")
	cfg.RepoDir = filepath.Join("..", "..")
	cfg.OutDir = t.TempDir()
	require.NoError(t, site.Build(cfg))
	srv := httptest.NewServer(site.Handler(cfg, false))
	defer srv.Close()

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(bin),
		chromedp.NoSandbox, // containers lack the user namespaces of Chromium's sandbox
		chromedp.Flag("disable-dev-shm-usage", true),
	)
	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()
	browserCtx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	err := chromedp.Do(browserCtx, chromedp.Navigate("about:blank"))
	require.NoError(t, err, "start %s", bin)

	pages := []string{"/", "/docs/", "/docs/guide/", "/docs/config/", "/docs/override/", "/docs/architecture/", notFoundPath}
	viewports := []struct {
		name          string
		width, height int64
		mobile        bool
	}{
		{"desktop", 1280, 800, false},
		{"mobile", 375, 740, true},
	}
	for _, page := range pages {
		for _, vp := range viewports {
			for _, scheme := range []string{"light", "dark"} {
				name := fmt.Sprintf("%s/%s/%s", strings.Trim(page, "/"), vp.name, scheme)
				t.Run(name, func(t *testing.T) {
					checkPage(t, browserCtx, srv.URL, page, vp.width, vp.height, vp.mobile, scheme)
				})
			}
		}
	}
}

func checkPage(t *testing.T, browserCtx context.Context, base, page string, width, height int64, mobile bool, scheme string) {
	var mu sync.Mutex
	var problems []string
	report := func(format string, args ...any) {
		mu.Lock()
		problems = append(problems, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	listener := func(ev any) {
		switch ev := ev.(type) {
		case *runtime.EventExceptionThrown:
			report("script exception: %s %s", ev.ExceptionDetails.Text, ev.ExceptionDetails.URL)
		case *runtime.EventConsoleAPICalled:
			if ev.Type == runtime.ConsoleAPICalledTypeError {
				report("console error: %d args", len(ev.Args))
			}
		case *log.EventEntryAdded:
			// The 404 page itself is logged as a failed resource.
			if ev.Entry.Level == log.EntryLevelError && !(page == notFoundPath && strings.HasSuffix(ev.Entry.URL, notFoundPath)) {
				report("browser error: %s (%s)", ev.Entry.Text, ev.Entry.URL)
			}
		case *network.EventResponseReceived:
			expected := page == notFoundPath && ev.Type == network.ResourceTypeDocument && ev.Response.Status == 404
			if ev.Response.Status >= 400 && !expected {
				report("HTTP %d: %s", ev.Response.Status, ev.Response.URL)
			}
		case *network.EventLoadingFailed:
			report("request failed: %s", ev.ErrorText)
		}
	}

	tab, cancel := chromedp.NewContext(browserCtx, chromedp.WithListener(listener))
	defer cancel()
	// The first call opens the tab; the timeout comes after it, else it would close the tab.
	_, err := chromedp.Call(tab, log.Enable, cdp.Empty{})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(tab, 30*time.Second)
	defer cancel()
	_, err = chromedp.Call(ctx, network.Enable, network.EnableParams{})
	require.NoError(t, err)
	media := emulation.SetEmulatedMediaParams{Features: []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: scheme}}}
	_, err = chromedp.Call(ctx, emulation.SetEmulatedMedia, media)
	require.NoError(t, err)
	var vpOpts []chromedp.EmulateViewportOption
	if mobile {
		vpOpts = append(vpOpts, chromedp.EmulateMobile, chromedp.EmulateTouch, chromedp.EmulatePortrait)
	}
	err = chromedp.Do(ctx,
		chromedp.EmulateViewport(width, height, vpOpts...),
		chromedp.Navigate(base+page),
		chromedp.WaitReady(chromedp.CSS("footer")),
	)
	require.NoError(t, err)

	title, err := chromedp.Run(ctx, chromedp.Title())
	require.NoError(t, err)
	assert.NotEmpty(t, title, "title")
	overflow, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.documentElement.scrollWidth > window.innerWidth`))
	require.NoError(t, err)
	assert.False(t, overflow, "page is wider than the viewport (horizontal scrolling)")
	broken, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](
		`[...document.images].filter(i => !i.complete || i.naturalWidth === 0).map(i => i.currentSrc || i.src)`))
	require.NoError(t, err)
	assert.Empty(t, broken, "images not loaded")
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, problems)
}
