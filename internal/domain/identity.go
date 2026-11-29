package domain

import (
	"regexp"
	"strings"

	"github.com/google/uuid"
)

var actorPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$`)

func ValidActorID(id string) bool {
	return actorPattern.MatchString(id)
}

// Service identities written by the platform itself. A human operator cannot
// claim them, so audit rows from the platform stay distinguishable.
var reservedActors = map[string]bool{"publication": true, "publication-worker": true, "migration": true, "system": true, "publication-control": true}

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
