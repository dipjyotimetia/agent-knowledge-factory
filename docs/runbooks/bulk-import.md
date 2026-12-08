# Bulk import of existing content

`kfactory import` turns a local folder of existing content (a wiki export, a
docs folder, saved HTML pages, Word files, PDFs) into draft OKF v0.3 concepts in
a local checkout of the knowledge repository. Without it, content gets in
only through gap, curator, pull request and merge, one item at a time. The
decision is [ADR 0021](../adr/0021-bulk-import.md).

The command is an offline converter. It never writes to Git, pushes, opens a
pull request, calls a model, fetches a URL or runs anything it reads. You
review the output, commit it on a branch and open a pull request. Publication
then validates the merged tree like any other change, with one rule for drafts:
a `status: draft` item that carries `x-akf-import` is not served, so the
release gate (and the bootstrap release) does not require it to cite an
authoritative source. Promoting it to `stable` is a change like any other: the
reviewer adds a registered `sources` entry, or the release is rejected with
`claim-evidence`.

## What it does

| Input | Extension | Conversion |
|---|---|---|
| Markdown | `.md`, `.markdown` | Kept as written. Source frontmatter is dropped, except a `title`. `<script>`, `<style>`, `<iframe>`, `<object>` and `<embed>` blocks are removed. |
| HTML | `.html`, `.htm` | Converted to Markdown: headings, paragraphs, lists, block quotes, inline and block code, emphasis, simple tables, and links to `http`, `https` or `mailto`. Scripts, styles, forms, frames, embedded objects, event handlers and every other attribute are dropped. Relative and `javascript:` links keep their text only. Images keep only their alt text. Nothing is fetched. |
| Plain text | `.txt`, `.text` | Paragraphs. Lines are escaped, so nothing becomes a heading or list by accident. |
| Word | `.docx` | Paragraph text from `word/document.xml`, headers and footers. `Title` and `HeadingN` styles become headings, numbered or bulleted paragraphs become list items. |
| PDF | `.pdf` | Literal text from text-showing operators, with bounded Flate inflation. No OCR. |

docx and PDF extraction is `internal/knowledge/textextract`, the same code the
SharePoint connector uses. It runs no external tool and has fixed limits: at
most 64 zip entries, a compression ratio of at most 100 per entry, and an
uncompressed size within `--max-file-bytes`. A PDF with a name that starts
with `/JavaScript`, `/JS`, `/Launch`, `/EmbeddedFile`, `/RichMedia`,
`/Encrypt`, `/FFilter` or `/FDecodeParms` is refused, and so is an
`/OpenAction` whose value is not a direct array (an array is the initial-view
destination LibreOffice writes; a dictionary or reference may be an action).
This holds inside Flate streams too: every Flate in a filter chain is applied
and each layer scanned, and a PNG or TIFF predictor is undone and both forms
are scanned. A PDF is also refused, because text in it could not be scanned,
when:

- a Flate stream does not inflate cleanly (a bad checksum or a truncation
  included), or the streams inflate past `--max-file-bytes` in total;
- it has more than 1024 streams, or a `stream` keyword with no `endstream`;
- any `/Filter` in a stream's dictionary names something other than Flate and
  the image-only DCT, JPX, CCITTFax and JBIG2 (LZW, ASCIIHex, ASCII85,
  RunLength, Crypt, an unknown filter), or is an indirect reference;
- a Flate stream's predictor parameters cannot be read (an indirect
  `/DecodeParms` or `/DP`, conflicting or out-of-range values), or a chain of
  more than one Flate filter carries a predictor;
- an image-only filter is used on a stream whose dictionary is not an image
  XObject (`/Subtype /Image`, and no `ObjStm`, `XRef` or `Form`).

A stream keyword is `stream` after `>>`, whitespace, a delimiter or a digit
(never after a letter or `/`), ending its line, so words such as `upstream` or
`Bitstream` in titles, font names and metadata are read normally. A bare `/F`
(external file) key is not refused. Scanned PDFs with no text layer produce no text and are skipped as
`extract-failed` or `empty`.

Every generated file looks like this:

```yaml
---
type: Note
title: Payment limits
description: The daily limit is 500 per account.
status: draft
tags: [imported]
x-akf-id: import-a43d38a847b7f908
x-akf-owner: payments-team
x-akf-domain: payments
generated:
    by: import:kfactory
    at: "2026-12-06T03:10:46Z"
x-akf-import:
    source: wiki/payments/limits.html
    format: html
    sha256: 9ea99021...
    imported_at: "2026-12-06T03:10:46Z"
---
```

- `status: draft`. Search, context and MCP serve only `stable` items, so
  imported content is invisible to agents until a reviewer edits the status to
  `stable` in a reviewed pull request. The trust tier is `unverified`: there is
  no `verified` event, and any `verified` or `status` in a source file is
  dropped.
- Provenance is in `x-akf-import`: the source label and path under the input
  root (never the absolute path on your machine), the SHA-256 of the raw input
  bytes and the import time. It is not put in `sources:`, because publication
  accepts a `sources` resource only when it is registered evidence. To ground an
  item in a registered source, add a `sources` entry during review.
- `x-akf-owner` is required. The run fails, and writes nothing, if any item has
  no owner.
- The frontmatter is produced by a YAML encoder, so no input text can close it
  or add a key.

## Running it

1. Check out the knowledge repository and create a branch.
2. Dry run. Nothing is written:

   ```sh
   kfactory import ./wiki-export --out ./knowledge --owner docs-team --domain payments --dry-run
   kfactory import ./wiki-export --out ./knowledge --mapping import-map.yaml --dry-run --format json > report.json
   ```

3. Read the report: counts by format, every skipped file with its reason, and
   validation findings. Fix the input or the mapping and repeat.
4. Run without `--dry-run`. The command writes only if every generated item
   validates, then validates the whole checkout again.
5. Run `kfactory validate ./knowledge`, review the diff, commit and open a pull
   request. Promote reviewed items to `stable` in that pull request or a later
   one.

Inputs can be several directories or files. Each directory becomes a label
(its base name, or `--label`), so the output is
`<out>/<prefix>/<label>/<path>.md`.

| Flag | Default | Meaning |
|---|---|---|
| `--out` | required | Local checkout to write into. It must not contain, or be inside, an input. |
| `--prefix` | `imported` | Directory under `--out`. Lowercase letters, digits and dashes. |
| `--label` | input directory name | Source label in provenance and paths. |
| `--owner`, `--domain` | none | `x-akf-owner` and `x-akf-domain`, validated by the lifecycle parser. |
| `--type` | `Note` | OKF type. |
| `--tag` | none | Extra tags, repeatable. `imported` is always added. |
| `--mapping` | none | YAML mapping file, see below. |
| `--redact-secrets` | off | Replace secret lines instead of skipping the file. |
| `--dry-run` | off | Write nothing. |
| `--format` | `text` | `text` or `json` report. |
| `--max-file-bytes` | 8 MiB | Larger inputs are skipped as `too-large`. |
| `--max-files` | 4000 | Refuse to run past this many candidate files (the publication gate's tree limit). |
| `--bundle-title` | `Imported knowledge` | Title of a new `index.md` when `--out` has none. |

### Mapping file

```yaml
defaults:
  owner: knowledge-team
  type: Reference
  tags: [legacy-wiki]
rules:
  - match: wiki/payments/      # label/path prefix
    owner: payments-team
    domain: payments
    tags: [payments]
```

The longest matching rule wins, then the command-line flags, then `defaults`.
Tags from all three are merged. Unknown keys are an error.

## Paths, collisions and re-runs

Each path segment is lowercased and reduced to letters, digits and dashes. The
extension is dropped and the result ends in `.md`. Names with a meaning of
their own in a bundle (`index`, `log`, `README`, `AGENTS`, `CONTRIBUTING`,
`SKILL`) get a `-page` suffix. Two sources with the same slug, or a slug that
an existing file already holds, get `-2`, `-3` and so on, in sorted source
order, so the same input gives the same paths.

A re-run finds earlier imports by `x-akf-import.source`, keeps their paths,
leaves an unchanged source alone (`unchanged`, no new timestamp) and rewrites a
changed one (`update`). A file the importer did not create is never
overwritten.

## Untrusted input

| Case | Result |
|---|---|
| Symlink (file or directory) | Skipped as `symlink`, never followed. Directories are read through `os.Root`, which refuses any path that leaves the input root. |
| Hidden file or directory (`.git`, `.env`) | Skipped as `hidden`. |
| Device, socket, pipe | Skipped as `not-regular`. |
| Larger than `--max-file-bytes` | Skipped as `too-large`. |
| Text file that is not UTF-8 or holds NUL | Skipped as `not-text`. A `.docx` that is not a zip or a `.pdf` without a PDF header is skipped as `not-docx` or `not-pdf`. |
| HTML nested past the parser's stack limit | Skipped as `extract-failed`. |
| Output over 1 MiB | Skipped as `output-too-large` (the publication per-file limit). |
| Secret pattern (the `internal/policy` scanner) | Skipped as `secret-detected` with rule names only. With `--redact-secrets`, each matching line (and every line of a PEM private key block) becomes `[redacted by import]`, the rule names are recorded in `x-akf-import.redacted_rules`, and the result is scanned again. A secret in a file path skips the file. |
| Control characters and bidirectional overrides | Removed. |
| Text that reads like an instruction ("ignore previous instructions") | Kept as data. Imported items are drafts. Retrieval marks every result untrusted, and the curator wraps knowledge with `curator.Untrusted`. |

The output checkout is written through `os.Root` too, with a temporary file and
a rename. A symlink inside `--out` cannot redirect a write outside it.

## Validation

Before writing, each generated file is parsed with `okf.ParseConcept`, checked
for a citable section (`internal/knowledge/sections`), secret-scanned, and run
through `lifecycle.Check` together with the existing concepts in `--out`, as
new items under a configured policy. That catches a missing owner, a malformed
lifecycle field and a duplicate `x-akf-id` or URI. After writing, the whole
checkout is validated again (OKF, Agent Skills, lifecycle). The command exits
non-zero when any error remains.
