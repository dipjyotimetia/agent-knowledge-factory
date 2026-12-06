package audit

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// minKeyBytes is the shortest HMAC key accepted: 256 bits.
const minKeyBytes = 32

// Keyring holds the HMAC keys of the audit chain. Current signs new rows and
// checkpoints. Every key, current or retired, verifies rows that name it.
type Keyring struct {
	current string
	keys    map[string][]byte
}

// NewKeyring builds a keyring. current must be one of keys.
func NewKeyring(current string, keys map[string][]byte) (*Keyring, error) {
	if current == "" {
		return nil, errors.New("audit keyring needs a current key id")
	}
	k := &Keyring{current: current, keys: map[string][]byte{}}
	for id, key := range keys {
		if len(key) < minKeyBytes {
			return nil, fmt.Errorf("audit key %q is shorter than %d bytes", id, minKeyBytes)
		}
		k.keys[id] = append([]byte(nil), key...)
	}
	if _, ok := k.keys[current]; !ok {
		return nil, fmt.Errorf("audit key %q is not in the keyring", current)
	}
	return k, nil
}

var active atomic.Pointer[Keyring]

// Configure sets the process keyring. nil means unkeyed SHA-256 rows.
func Configure(k *Keyring) { active.Store(k) }

func keyring() *Keyring { return active.Load() }

func (k *Keyring) signing() (string, []byte) {
	if k == nil {
		return "", nil
	}
	return k.current, k.keys[k.current]
}

func (k *Keyring) lookup(id string) ([]byte, bool) {
	if k == nil {
		return nil, false
	}
	key, ok := k.keys[id]
	return key, ok
}

// KeyConfig mirrors config.Audit field for field, so a caller converts with
// audit.KeyConfig(cfg.Audit). It lives here so audit does not import config,
// which imports storage/postgres, which imports audit.
type KeyConfig struct {
	HMACKeyRef    string
	HMACKeyID     string
	VerifyKeyRefs map[string]string
}

// Setup resolves the env:NAME references of cfg and configures the process
// keyring. A configured reference whose variable is empty or short fails, so a
// process never silently falls back to unkeyed hashes.
func Setup(cfg KeyConfig, lookup func(string) string) error {
	if cfg.HMACKeyRef == "" {
		Configure(nil)
		return nil
	}
	keys := map[string][]byte{}
	refs := map[string]string{cfg.HMACKeyID: cfg.HMACKeyRef}
	for id, ref := range cfg.VerifyKeyRefs {
		refs[id] = ref
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ref, err := akfsource.ParseSecretRef(refs[id])
		if err != nil || ref.Kind != akfsource.SecretEnv {
			return fmt.Errorf("audit key %q: reference must be env:NAME", id)
		}
		value := strings.TrimSpace(lookup(akfsource.EnvKey(ref)))
		if value == "" {
			return fmt.Errorf("audit key %q: %s is not set", id, akfsource.EnvKey(ref))
		}
		keys[id] = []byte(value)
	}
	k, err := NewKeyring(cfg.HMACKeyID, keys)
	if err != nil {
		return err
	}
	Configure(k)
	return nil
}
