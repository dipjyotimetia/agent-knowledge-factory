package akfsource

import (
	"fmt"
	"regexp"
)

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Pin is the identity stored with one snapshot. Version is the provider's
// immutable version or etag.
type Pin struct {
	SourceID string
	Location string
	Version  string
	Digest   string
}

// EvidencePin checks that a snapshot can be stored. The digest is of the
// sanitised bytes. A snapshot that fails this check is not evidence.
func EvidencePin(snap Snapshot) (Pin, error) {
	if snap.SourceID == "" || snap.Location == "" || snap.Version == "" || len(snap.Version) > 200 || len(snap.Location) > 1000 {
		return Pin{}, fmt.Errorf("%w: identity", ErrUnpinned)
	}
	if !digestPattern.MatchString(snap.Digest) {
		return Pin{}, fmt.Errorf("%w: digest", ErrUnpinned)
	}
	return Pin{SourceID: snap.SourceID, Location: snap.Location, Version: snap.Version, Digest: snap.Digest}, nil
}
