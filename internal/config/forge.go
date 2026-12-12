package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Forge bounds what the knowledge-repository client reads from GitHub in one
// tree, how long one call may take and how it retries reads. A zero field
// means the default. Values come from environment variables (LoadForge),
// which Load reads into Config.Forge.
//
// Memory: a verified tree is held in memory as one string per file, so a
// worker can hold roughly MaxTreeBytes for each tree a release reads (head,
// base and PR base; trees with the same Git tree ID are read once per run).
// Size the worker for about 3 x MaxTreeBytes plus the search index build.
type Forge struct {
	// MaxTreeNodes caps tree entries (files and directories) in one tree.
	MaxTreeNodes int
	// MaxTreeBytes caps the summed size of every file in one tree.
	MaxTreeBytes int64
	// MaxFileBytes caps one file.
	MaxFileBytes int
	// DisableTarball turns off the single tarball download and reads every
	// blob with its own API call.
	DisableTarball bool
	// BlobConcurrency bounds parallel blob reads when the tarball is off,
	// failed, or omitted a file.
	BlobConcurrency int
	// TarballTimeout bounds one tarball download, body included.
	TarballTimeout time.Duration
	// MaxRetries is the number of retries for an idempotent GET after a
	// network error, a 5xx, or a rate limit. RetriesDisabled turns them off.
	MaxRetries      int
	RetriesDisabled bool
	// MaxRetryWait bounds one wait. A Retry-After or rate-limit reset beyond
	// it is not waited for: the response goes back to the caller.
	MaxRetryWait time.Duration
	// Timeout is AKF_GITHUB_TIMEOUT, the HTTP client timeout of one GitHub
	// or GitHub App call.
	Timeout time.Duration
}

// Forge defaults and ceilings. A configured value above a ceiling is refused.
const (
	ForgeDefaultMaxTreeNodes    = 50_000
	ForgeMaxTreeNodes           = 1_000_000
	ForgeDefaultMaxTreeBytes    = 512 << 20
	ForgeMaxTreeBytes           = 4 << 30
	ForgeDefaultMaxFileBytes    = 1 << 20
	ForgeMaxFileBytes           = 8 << 20 // the blob API answer is base64 inside a 16 MiB response cap
	ForgeDefaultBlobConcurrency = 8
	ForgeMaxBlobConcurrency     = 64
	ForgeDefaultTarballTimeout  = 10 * time.Minute
	ForgeDefaultMaxRetries      = 3
	ForgeMaxRetries             = 10
	ForgeDefaultMaxRetryWait    = time.Minute
	ForgeMaxRetryWait           = 15 * time.Minute
	ForgeDefaultTimeout         = 30 * time.Second
)

// LoadForge reads the AKF_FORGE_* and AKF_GITHUB_* limits and timeouts. An unset variable
// keeps the default. An invalid or out-of-range value is an error, so a typo
// does not silently restore a limit the operator meant to change.
func LoadForge(lookup Lookup) (Forge, error) {
	if lookup == nil {
		return Forge{}.Normalized(), nil
	}
	var f Forge
	var err error
	if f.MaxTreeNodes, err = forgeInt(lookup, "AKF_FORGE_MAX_TREE_NODES", 1, ForgeMaxTreeNodes); err != nil {
		return Forge{}, err
	}
	total, err := forgeInt(lookup, "AKF_FORGE_MAX_TREE_BYTES", 1, ForgeMaxTreeBytes)
	if err != nil {
		return Forge{}, err
	}
	f.MaxTreeBytes = int64(total)
	if f.MaxFileBytes, err = forgeInt(lookup, "AKF_FORGE_MAX_FILE_BYTES", 1, ForgeMaxFileBytes); err != nil {
		return Forge{}, err
	}
	if f.BlobConcurrency, err = forgeInt(lookup, "AKF_FORGE_BLOB_CONCURRENCY", 1, ForgeMaxBlobConcurrency); err != nil {
		return Forge{}, err
	}
	if raw := strings.TrimSpace(lookup("AKF_FORGE_TARBALL")); raw != "" {
		on, err := strconv.ParseBool(raw)
		if err != nil {
			return Forge{}, fmt.Errorf("AKF_FORGE_TARBALL: %w", err)
		}
		f.DisableTarball = !on
	}
	if f.TarballTimeout, err = forgeDuration(lookup, "AKF_FORGE_TARBALL_TIMEOUT", time.Hour); err != nil {
		return Forge{}, err
	}
	if raw := strings.TrimSpace(lookup("AKF_GITHUB_MAX_RETRIES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > ForgeMaxRetries {
			return Forge{}, fmt.Errorf("AKF_GITHUB_MAX_RETRIES must be 0..%d", ForgeMaxRetries)
		}
		f.MaxRetries, f.RetriesDisabled = n, n == 0
	}
	if f.MaxRetryWait, err = forgeDuration(lookup, "AKF_GITHUB_MAX_RETRY_WAIT", ForgeMaxRetryWait); err != nil {
		return Forge{}, err
	}
	if raw := strings.TrimSpace(lookup("AKF_GITHUB_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Forge{}, errors.New("AKF_GITHUB_TIMEOUT must be a positive duration")
		}
		f.Timeout = d
	}
	return f.Normalized(), nil
}

// Normalized fills zero fields with defaults and clamps values to the
// ceilings. Code that builds a client by hand gets the same limits.
func (f Forge) Normalized() Forge {
	clamp := func(v, def, ceiling int) int {
		if v <= 0 {
			return def
		}
		return min(v, ceiling)
	}
	f.MaxTreeNodes = clamp(f.MaxTreeNodes, ForgeDefaultMaxTreeNodes, ForgeMaxTreeNodes)
	if f.MaxTreeBytes <= 0 {
		f.MaxTreeBytes = ForgeDefaultMaxTreeBytes
	}
	f.MaxTreeBytes = min(f.MaxTreeBytes, ForgeMaxTreeBytes)
	f.MaxFileBytes = clamp(f.MaxFileBytes, ForgeDefaultMaxFileBytes, ForgeMaxFileBytes)
	f.BlobConcurrency = clamp(f.BlobConcurrency, ForgeDefaultBlobConcurrency, ForgeMaxBlobConcurrency)
	if f.TarballTimeout <= 0 {
		f.TarballTimeout = ForgeDefaultTarballTimeout
	}
	if f.RetriesDisabled {
		f.MaxRetries = 0
	} else {
		f.MaxRetries = clamp(f.MaxRetries, ForgeDefaultMaxRetries, ForgeMaxRetries)
	}
	if f.MaxRetryWait <= 0 {
		f.MaxRetryWait = ForgeDefaultMaxRetryWait
	}
	f.MaxRetryWait = min(f.MaxRetryWait, ForgeMaxRetryWait)
	if f.Timeout <= 0 {
		f.Timeout = ForgeDefaultTimeout
	}
	return f
}

func forgeInt(lookup Lookup, name string, low, high int) (int, error) {
	raw := strings.TrimSpace(lookup(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < low || n > high {
		return 0, fmt.Errorf("%s must be an integer in %d..%d", name, low, high)
	}
	return n, nil
}

func forgeDuration(lookup Lookup, name string, high time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(lookup(name))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > high {
		return 0, fmt.Errorf("%s must be a positive duration up to %s", name, high)
	}
	return d, nil
}
