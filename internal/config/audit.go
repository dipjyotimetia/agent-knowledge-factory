package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Audit configures the keyed audit hash chain. Every field is optional. With
// no HMACKeyRef the chain uses versioned, unkeyed SHA-256: anyone who can write
// to the database can recompute it, so external checkpoints are the only
// tamper evidence. With a key, new rows and checkpoints are HMAC-SHA256 under
// HMACKeyID. VerifyKeyRefs holds retired keys that only verify older rows.
// Every reference is env:NAME. The key itself is never a field of this struct.
type Audit struct {
	HMACKeyRef    string            `yaml:"hmac_key_ref"`
	HMACKeyID     string            `yaml:"hmac_key_id"`
	VerifyKeyRefs map[string]string `yaml:"verify_key_refs"`
}

var auditKeyID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// Resolve applies AKF_AUDIT_HMAC_KEY_REF and AKF_AUDIT_HMAC_KEY_ID and checks
// the references. It does not read the key.
func (a Audit) Resolve(lookup Lookup) (Audit, error) {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	a.HMACKeyRef = strings.TrimSpace(firstNonEmpty(lookup("AKF_AUDIT_HMAC_KEY_REF"), a.HMACKeyRef))
	a.HMACKeyID = strings.TrimSpace(firstNonEmpty(lookup("AKF_AUDIT_HMAC_KEY_ID"), a.HMACKeyID))
	if a.HMACKeyRef != "" && a.HMACKeyID == "" {
		a.HMACKeyID = "k1"
	}
	if err := a.validate(); err != nil {
		return Audit{}, err
	}
	return a, nil
}

func (a Audit) validate() error {
	if a.HMACKeyRef == "" && a.HMACKeyID != "" {
		return fmt.Errorf("audit.hmac_key_id needs audit.hmac_key_ref")
	}
	if a.HMACKeyRef != "" {
		if !auditKeyID.MatchString(a.HMACKeyID) {
			return fmt.Errorf("audit.hmac_key_id must match %s", auditKeyID)
		}
		if !envRef(a.HMACKeyRef) {
			return fmt.Errorf("audit.hmac_key_ref must be env:NAME")
		}
	}
	ids := make([]string, 0, len(a.VerifyKeyRefs))
	for id := range a.VerifyKeyRefs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !auditKeyID.MatchString(id) {
			return fmt.Errorf("audit.verify_key_refs: key id %q must match %s", id, auditKeyID)
		}
		if id == a.HMACKeyID {
			return fmt.Errorf("audit.verify_key_refs: %q is the current key id", id)
		}
		if !envRef(a.VerifyKeyRefs[id]) {
			return fmt.Errorf("audit.verify_key_refs: %q must be env:NAME", id)
		}
	}
	return nil
}

func envRef(raw string) bool {
	ref, err := akfsource.ParseSecretRef(raw)
	return err == nil && ref.Kind == akfsource.SecretEnv
}
