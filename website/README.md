# kastl.dev

The website of kastl, published to GitHub Pages at [kastl.dev](https://kastl.dev) by
[.github/workflows/website.yml](../.github/workflows/website.yml) on every push to `master` that
touches it. A Go module of its own, so its dependencies stay out of kastl's `go.mod`.

```sh
task website:serve     # http://127.0.0.1:8080/, rebuilt on reload when a source changed
task website:build     # website/build/site, with a check of all internal links and anchors
task website:test      # generator tests, then every page in headless Chromium (CHROME_BIN)
```

(From kastl's root; inside `website/` the same tasks run without the `website:` prefix.)

## Sources

- The docs pages render kastl's own files: [docs/guide.md](../docs/guide.md),
  [docs/architecture.md](../docs/architecture.md),
  [.kastl/config.sample.yaml](../.kastl/config.sample.yaml) and
  [.kastl/override.sample.yaml](../.kastl/override.sample.yaml); the list is `site.Docs`. Relative
  links are rewritten at build time: links to another doc lead to its page, all others to the file
  on GitHub. A link to a file that does not exist fails the build, as does a broken anchor, so
  keep heading names in mind when linking to them. GitHub alerts (`> [!NOTE]`, `[!TIP]`,
  `[!IMPORTANT]`, `[!WARNING]`, `[!CAUTION]`) become callout boxes, so they look alike on GitHub
  and the website. Doc pages end with links to the previous and next doc in `site.Docs` order.
- The landing page (`site/templates/index.html`) repeats parts of the [README](../README.md)
  (install, commands, security model): change both together. The release key and its
  fingerprint come from [release-signers](../release-signers) itself. The command list mirrors
  `kastl help`: update it when a command or its description changes.
- The logos come from `docs/`; `site/static/` holds the styles, the script, the favicon and
  `CNAME`.

## Layout

- `site/templates/`: Go `html/template`s: landing page, docs pages, shared parts (`base.html`).
- `cmd/site`, `internal/site`: generator (goldmark, chroma), link check and dev server.
- `tests/`: browser tests (chromedp): no script errors, failed requests, broken images or
  horizontal overflow, in desktop and mobile size, light and dark.
