package learning_test

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

type pgxTx = pgx.Tx

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// causal matches words that assert a cause. The report may say that a figure is
// not proof of causality and that a link is suspected, and may not say that one
// thing caused, produced or explained another.
var causal = regexp.MustCompile(`(?i)\b(caused|causes|causing|because|resulted in|led to|leads to|driven by|thanks to|due to|attributable to|explained by|improved because)\b`)

func containsAny(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
