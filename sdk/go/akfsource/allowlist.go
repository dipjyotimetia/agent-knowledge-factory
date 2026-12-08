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
// An empty root list allows every location.
//
// A root is matched only at the start of the object part of a location, never
// somewhere inside it: for "scheme://rest" the provider prefix (the scheme and
// the container segments the provider puts first, see containerSegments) is
// skipped, and the root must equal the rest or be followed by "/". So root
// "docs/a.md" allows "github://o/r/docs/a.md" and "github://o/r/docs/a.md/x"
// but not "github://o/r/x/docs/a.md". A root that names a scheme
// ("github://o/r/docs/") is matched against the whole location, which also
// pins the container. A root ending in "/" is a prefix. A location without a
// scheme is matched from its start.
func (a Allowlist) AllowsRoot(location string) bool {
	if len(a.Roots) == 0 {
		return true
	}
	object := objectPart(location)
	for _, root := range a.Roots {
		if root == "" {
			continue
		}
		target := object
		if strings.Contains(root, "://") {
			target = location
		}
		if underRoot(target, root) {
			return true
		}
	}
	return false
}

// containerSegments is the number of leading segments after "scheme://" that
// name a container rather than an object: owner and repository for GitHub,
// the collection ("drives" or "sites") for SharePoint, the channel for Slack.
// A scheme not listed has none.
var containerSegments = map[string]int{"github": 2, "sharepoint": 1, "slack": 1}

// objectPart is location without its provider prefix. A location that does
// not have as many segments as its provider's prefix has no object part.
func objectPart(location string) string {
	scheme, rest, ok := strings.Cut(location, "://")
	if !ok {
		return location
	}
	for range containerSegments[strings.ToLower(scheme)] {
		_, after, found := strings.Cut(rest, "/")
		if !found {
			return ""
		}
		rest = after
	}
	return rest
}

func underRoot(target, root string) bool {
	if target == "" {
		return false
	}
	if strings.HasSuffix(root, "/") {
		return strings.HasPrefix(target, root) || target == strings.TrimSuffix(root, "/")
	}
	return target == root || strings.HasPrefix(target, root+"/")
}
