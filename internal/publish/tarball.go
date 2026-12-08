package publish

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

var errTarballUnavailable = errors.New("github tarball unavailable")

// tarballFiles downloads the repository tarball for the exact commit and adds
// every file whose bytes match its Git blob ID in the listing to files.
//
// The tarball is untrusted bytes. An entry that is not a regular file or a
// directory (symlink, hard link, device, FIFO), a path that escapes the
// archive root or is not a safe tree path, a case-insensitive duplicate, or
// any entry not in the listing is ErrUnsafeTree: a forge whose archive
// disagrees with its own tree listing is not trusted for this release.
//
// A file whose size or blob ID does not match is skipped, not accepted; the
// caller fetches it from the blob API and checks it again. That covers
// export-subst and export-ignore in .gitattributes, which change or drop
// files in an archive. Any transport, gzip or tar framing failure returns
// errTarballUnavailable and the caller falls back to blob reads.
func (g *GitHub) tarballFiles(ctx context.Context, commit string, blobs []listedBlob, dirs map[string]bool, files map[string]string, limits config.Forge) error {
	if !validSHA(commit) {
		return ErrUnsafeTree
	}
	expected := make(map[string]listedBlob, len(blobs))
	for _, blob := range blobs {
		expected[blob.path] = blob
	}
	resp, err := g.send(ctx, http.MethodGet, g.repoPath("/tarball/"+commit), nil, g.tarballClient(limits))
	if err != nil {
		return fmt.Errorf("%w: %w", errTarballUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, peekLimit))
		return fmt.Errorf("%w: %w", errTarballUnavailable, g.statusError(http.MethodGet, resp.StatusCode, resp.Header, peek))
	}
	// Headers and padding cost at most a few 512-byte blocks per entry
	// (PAX records for long names included).
	overhead := int64(len(blobs)+len(dirs)+8) * 4096
	capped := &limitedReader{r: resp.Body, n: limits.MaxTreeBytes + overhead + (1 << 20)}
	zr, err := gzip.NewReader(capped)
	if err != nil {
		return fmt.Errorf("%w: %w", errTarballUnavailable, err)
	}
	defer zr.Close()
	plain := &limitedReader{r: zr, n: limits.MaxTreeBytes + overhead}
	tr := tar.NewReader(plain)
	root := ""
	seen := map[string]bool{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, tar.ErrInsecurePath) {
			return ErrUnsafeTree
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errTarballUnavailable, err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// git archive records the commit ID as the global comment.
			if comment, ok := header.PAXRecords["comment"]; ok && comment != commit {
				return ErrUnsafeTree
			}
			continue
		}
		name := header.Name
		isDir := header.Typeflag == tar.TypeDir
		if isDir {
			name = strings.TrimSuffix(name, "/")
		}
		if root == "" {
			// The first entry is the single archive root directory.
			if !isDir || !SafeTreePath(name) || strings.Contains(name, "/") {
				return ErrUnsafeTree
			}
			root = name
			continue
		}
		rel, ok := strings.CutPrefix(name, root+"/")
		if !ok || !SafeTreePath(rel) {
			return ErrUnsafeTree
		}
		key := strings.ToLower(rel)
		if seen[key] {
			return ErrUnsafeTree
		}
		seen[key] = true
		switch header.Typeflag {
		case tar.TypeDir:
			if !dirs[rel] {
				return ErrUnsafeTree
			}
		case tar.TypeReg: // archive/tar reports the old TypeRegA as TypeReg
			want, ok := expected[rel]
			if !ok {
				return ErrUnsafeTree
			}
			if header.Size != int64(want.size) || header.Size > int64(limits.MaxFileBytes) {
				continue // fetched and checked from the blob API
			}
			body := make([]byte, header.Size)
			if _, err := io.ReadFull(tr, body); err != nil {
				return fmt.Errorf("%w: %w", errTarballUnavailable, err)
			}
			if content := string(body); blobMatches(content, want.sha, want.size) {
				files[rel] = content
			}
		default:
			// Symlinks, hard links, devices, FIFOs and anything else.
			return ErrUnsafeTree
		}
	}
	if root == "" {
		return fmt.Errorf("%w: empty archive", errTarballUnavailable)
	}
	return nil
}

// tarballClient is g.HTTP with a download-sized timeout and a redirect check:
// GitHub answers the tarball request with a redirect to codeload. Only the
// API host itself or its codeload host is followed, over the same scheme.
func (g *GitHub) tarballClient(limits config.Forge) *http.Client {
	base := g.HTTP
	if base == nil {
		base = &http.Client{}
	}
	client := *base
	client.Timeout = limits.TarballTimeout
	apiURL, _ := url.Parse(strings.TrimRight(g.BaseURL, "/"))
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many tarball redirects")
		}
		if apiURL == nil || !allowedTarballRedirect(apiURL, req.URL) {
			return errors.New("refusing tarball redirect")
		}
		if base.CheckRedirect != nil {
			return base.CheckRedirect(req, via)
		}
		return nil
	}
	return &client
}

func allowedTarballRedirect(api, target *url.URL) bool {
	if target.Scheme != api.Scheme || target.User != nil {
		return false
	}
	host, apiHost := strings.ToLower(target.Host), strings.ToLower(api.Host)
	switch {
	case host == apiHost:
		return true // GitHub Enterprise Server serves /_codeload on its own host.
	case apiHost == "api.github.com":
		return host == "codeload.github.com"
	default:
		return host == "codeload."+strings.TrimPrefix(apiHost, "api.")
	}
}

// limitedReader fails, rather than returning EOF, once more than n bytes are
// read, so an oversized archive is an error and not a silently cut tree.
type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		var probe [1]byte
		if n, err := l.r.Read(probe[:]); n == 0 && errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		return 0, errors.New("github tarball exceeds size limit")
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}
