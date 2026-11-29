package learning

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	taskPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	entityPattern  = regexp.MustCompile(`^kb://[A-Za-z0-9._~/@:+%-]{1,490}$`)
	releasePattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
)

// SafeTask returns the task kind when it is a plain identifier, otherwise
// "unknown". The value ends up in gap text, so it is checked again here.
func SafeTask(task string) string {
	if taskPattern.MatchString(task) {
		return task
	}
	return "unknown"
}

// SafeEntity returns a knowledge URI in the shareable kb:// form or EntityNone.
func SafeEntity(entity string) string {
	if entityPattern.MatchString(entity) {
		return entity
	}
	return EntityNone
}

// SafeRelease returns a commit-shaped release or "unknown".
func SafeRelease(release string) string {
	if releasePattern.MatchString(release) {
		return release
	}
	return "unknown"
}

// Signature is the stable identity of a hypothesis: kind, task kind, failure
// class, knowledge entity and observed release. It never contains a message,
// a run ID or an actor, so repeated runs of the same problem share it and two
// entities, two task scopes or two releases never merge on an error token.
func Signature(kind Kind, task string, reason Reason, entity, release string) string {
	return digest("signature", string(kind), task, string(reason), entity, release)
}

// Family is the signature without the release. Candidates in one family at
// different releases are one recurrence history with separate evidence.
func Family(kind Kind, task string, reason Reason, entity string) string {
	return digest("family", string(kind), task, string(reason), entity)
}

func digest(parts ...string) string {
	sum := sha256.Sum256([]byte("akf-learning/v1\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}
