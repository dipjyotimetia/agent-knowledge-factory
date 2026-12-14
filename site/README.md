# Documentation site

`site/` renders the repository's Markdown (the README, `docs/`, runbooks, ADRs,
the banking fixture README and the project files) into a static, editorial-styled
website, published to GitHub Pages by `.github/workflows/pages.yml` from `main`.

It is a separate Go module so its Markdown dependency stays out of the service's
`go.mod`. It runs nothing from the documents and fetches nothing at build time;
the pages load their fonts from Google Fonts and, on pages with a Mermaid block,
Mermaid from jsDelivr.

```bash
make site         # test the generator and write site/out
make site-serve   # then serve it on http://localhost:8000
```

- `main.go` picks the source files (`sources`), renders them with goldmark,
  rewrites links between rendered pages to `.html`, sends links to any other
  repository file to GitHub, and fails on a link to a file that does not exist.
- `templates/` holds the landing page (`index.html`), the article layout
  (`page.html`) and shared partials (`base.html`).
- `assets/` holds the stylesheet and a small script (edition toggle, table of
  contents highlight, contents filter).

To add a page, put the Markdown under one of the globs in `sources`, or add an
entry. The build fails if a document links to a file that is not in the
repository. The Pages CI build also checks internal paths and fragments in every generated HTML page, including the landing page and shared templates.

## Enabling Pages

In the repository settings, under **Pages**, set **Source** to **GitHub
Actions**. The next push to `main` that touches the docs deploys the site, or
run the workflow by hand from the Actions tab.
