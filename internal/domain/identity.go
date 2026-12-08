package domain

import (
	"regexp"
	"strings"

	"github.com/google/uuid"
)

var actorPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$`)

// ValidActorID reports whether id is a well-formed actor identifier.
func ValidActorID(id string) bool {
	return actorPattern.MatchString(id)
}

// Service identities written by the platform itself. A human operator cannot
// claim them, so audit rows from the platform stay distinguishable.
var reservedActors = map[string]bool{"publication": true, "publication-worker": true, "migration": true, "system": true, "publication-control": true,
	DetectorActor: true}

// DetectorActor is the synthetic identity under which the worker's learning
// detector files gaps. It is assigned only by trusted worker code. No bearer
// token, stdio binding, trace owner or operator may use it.
const DetectorActor = "detector"

// ValidClientActorID accepts a stable actor ID for a client credential. It
// rejects the platform's own synthetic identities, so a client token cannot
// borrow the detector's identity or share its idempotency namespace.
func ValidClientActorID(id string) bool {
	return ValidActorID(id) && !strings.EqualFold(id, DetectorActor)
}

// ValidOperatorID accepts a stable actor ID that is not a platform identity.
func ValidOperatorID(id string) bool {
	return ValidActorID(id) && !reservedActors[strings.ToLower(id)]
}

// TraceID accepts the exact wire form and returns the UUID portion.
func TraceID(ref string) (string, bool) {
	id, ok := strings.CutPrefix(ref, "trace:")
	if !ok || len(id) != 36 {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	return id, err == nil && parsed != uuid.Nil && parsed.String() == id
}
