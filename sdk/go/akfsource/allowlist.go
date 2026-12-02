package akfsource

import (
	"net"
	"strings"
)

// Allowlist is the host and path scope of one source. Hosts are "host" or
// "host:port". A host without a port matches the scheme's default port only.
// PathPrefixes, when set, restrict the request path. An empty prefix list
// allows every path on an allowlisted host. Roots are provider locations
// (page ids, site ids, library ids), not HTTP paths.
type Allowlist struct {
	Hosts        []string
	PathPrefixes []string
	Roots        []string
}

// AllowsHost reports whether host, port and scheme are in the list. The
// caller resolves an empty port to the scheme default before calling. A
// listed value with a port matches that port only.
func (a Allowlist) AllowsHost(host, port, scheme string) bool {
	host = strings.ToLower(host)
	for _, allowed := range a.Hosts {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		if allowed == "" {
			continue
		}
		if ah, ap, err := net.SplitHostPort(allowed); err == nil {
			if ah == host && ap == port {
				return true
			}
			continue
		}
		def := map[string]string{"https": "443", "http": "80"}[scheme]
		if allowed == host && port == def {
			return true
		}
	}
	return false
}

// AllowsPath reports whether path is under a configured prefix. An empty
// prefix list allows every path.
func (a Allowlist) AllowsPath(path string) bool {
	if len(a.PathPrefixes) == 0 {
		return true
	}
	for _, prefix := range a.PathPrefixes {
		if prefix != "" && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// AllowsRoot reports whether location is a configured root or sits under one.
// An empty root list allows every location. A root ending in "/" is a prefix.
// Any other root matches that location, a location under "root/", or a
// location that ends with "://root" or "/root".
func (a Allowlist) AllowsRoot(location string) bool {
	if len(a.Roots) == 0 {
		return true
	}
	for _, root := range a.Roots {
		if root == "" {
			continue
		}
		switch {
		case location == root:
			return true
		case strings.HasSuffix(root, "/") && strings.HasPrefix(location, root):
			return true
		case strings.HasPrefix(location, root+"/"):
			return true
		case strings.HasSuffix(location, "://"+root) || strings.HasSuffix(location, "/"+root):
			return true
		case strings.Contains(location, "/"+root+"/"):
			return true
		}
	}
	return false
}
