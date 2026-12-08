package audit_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type chainRig struct {
	t    *testing.T
	ws   string
	app  *postgres.DB
	pool *pgxpool.Pool
}

func newChainRig(t *testing.T, ws string) *chainRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		// Also runs from t.Cleanup, after t.Context is cancelled.
		_, _ = pool.Exec(context.Background(), "DELETE FROM audit_events WHERE workspace_id = $1", ws)
		_, _ = pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", ws)
	}
	cleanup()
	t.Cleanup(func() { cleanup(); pool.Close(); audit.Configure(nil) })
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: "Audit", KnowledgeRepo: "k"}); err != nil {
		t.Fatal(err)
	}
	return &chainRig{t: t, ws: ws, app: app, pool: pool}
}

func (r *chainRig) append(n int) {
	r.t.Helper()
	for i := range n {
		if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := audit.Append(ctx, tx, r.ws, audit.Event{Actor: "a", RequestID: "req", Action: "x", ObjectType: "t", ObjectID: "1", Details: map[string]any{"n": i}})
			return err
		}); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *chainRig) verify() (audit.Report, error) {
	var rep audit.Report
	err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rep, err = audit.VerifyReport(ctx, tx, r.ws)
		return err
	})
	return rep, err
}

// tamper runs stmt as a superuser with row triggers disabled: the strongest
// database writer, who is not stopped by the immutability trigger.
func (r *chainRig) tamper(stmt string, args ...any) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		r.t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, stmt, args...); err != nil {
		r.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		r.t.Fatal(err)
	}
}

func testKeyring(t *testing.T, current string, ids ...string) *audit.Keyring {
	t.Helper()
	keys := map[string][]byte{}
	for _, id := range ids {
		keys[id] = []byte(strings.Repeat(id, 32))
	}
	k, err := audit.NewKeyring(current, keys)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func wantBroken(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, audit.ErrBrokenChain) {
		t.Fatalf("Verify = %v, want ErrBrokenChain", err)
	}
}

func TestBlankedChainDoesNotVerify(t *testing.T) {
	r := newChainRig(t, "audit-blank")
	r.append(3)
	if rep, err := r.verify(); err != nil || rep.Rows != 3 || rep.HeadSeq != 3 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	// Blanking every hash used to verify clean.
	r.tamper("UPDATE audit_events SET event_hash = '', prev_hash = '' WHERE workspace_id = $1", r.ws)
	_, err := r.verify()
	wantBroken(t, err)
	// So does moving a row to chain_seq 0. Moving every row there is refused:
	// a position in the chain is unique (TestChainPositionIsUnique).
	r.tamper("UPDATE audit_events SET chain_seq = 0 WHERE workspace_id = $1 AND chain_seq = 3", r.ws)
	_, err = r.verify()
	wantBroken(t, err)
}

func TestChainPositionIsUnique(t *testing.T) {
	r := newChainRig(t, "audit-unique-seq")
	r.append(2)
	_, err := r.pool.Exec(t.Context(), `INSERT INTO audit_events(id, workspace_id, actor, request_id, action, object_type, object_id, prev_hash, event_hash, chain_seq)
		VALUES (gen_random_uuid(), $1, 'a', 'r', 'x', 't', '2', '', repeat('a', 64), 2)`, r.ws)
	if err == nil || !strings.Contains(err.Error(), "audit_events_chain_seq_key") {
		t.Fatalf("a duplicate chain position was stored: %v", err)
	}
	if rep, err := r.verify(); err != nil || rep.HeadSeq != 2 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
}

func TestPartiallyBlankedAndGappedChainsFail(t *testing.T) {
	r := newChainRig(t, "audit-partial")
	r.append(3)
	r.tamper("UPDATE audit_events SET event_hash = '', prev_hash = '' WHERE workspace_id = $1 AND chain_seq = 3", r.ws)
	_, err := r.verify()
	wantBroken(t, err)

	r2 := newChainRig(t, "audit-gap")
	r2.append(3)
	r2.tamper("DELETE FROM audit_events WHERE workspace_id = $1 AND chain_seq = 2", r2.ws)
	_, err = r2.verify()
	wantBroken(t, err)
}

func TestV2HashCoversSeqTimeAndRequest(t *testing.T) {
	for name, stmt := range map[string]string{
		"created_at": "UPDATE audit_events SET created_at = created_at - interval '1 day' WHERE workspace_id = $1 AND chain_seq = 1",
		"request_id": "UPDATE audit_events SET request_id = 'forged' WHERE workspace_id = $1 AND chain_seq = 1",
		"actor":      "UPDATE audit_events SET actor = 'evil' WHERE workspace_id = $1 AND chain_seq = 1",
	} {
		t.Run(name, func(t *testing.T) {
			r := newChainRig(t, "audit-v2-"+strings.ReplaceAll(name, "_", "-"))
			r.append(2)
			r.tamper(stmt, r.ws)
			_, err := r.verify()
			wantBroken(t, err)
		})
	}
}

func TestUnhashedRowNeverVerifies(t *testing.T) {
	r := newChainRig(t, "audit-unhashed")
	// An unhashed chain_seq 0 row ahead of the chain is not accepted.
	r.tamper(`INSERT INTO audit_events(id, workspace_id, actor, request_id, action, object_type, object_id, chain_seq)
		VALUES (gen_random_uuid(), $1, 'a', 'r', 'x', 't', '0', 0)`, r.ws)
	r.append(1)
	_, err := r.verify()
	wantBroken(t, err)
}

func TestOnlyHashVersion2IsStored(t *testing.T) {
	r := newChainRig(t, "audit-version")
	_, err := r.pool.Exec(t.Context(), `INSERT INTO audit_events(id, workspace_id, actor, request_id, action, object_type, object_id, prev_hash, event_hash, chain_seq, hash_version)
		VALUES (gen_random_uuid(), $1, 'a', 'r', 'x', 't', '1', '', repeat('a', 64), 1, 1)`, r.ws)
	if err == nil || !strings.Contains(err.Error(), "audit_events_hash_version_check") {
		t.Fatalf("a version 1 row was stored: %v", err)
	}
}

func TestKeyedChain(t *testing.T) {
	r := newChainRig(t, "audit-keyed")
	r.append(1) // unkeyed before the key is enabled
	audit.Configure(testKeyring(t, "k1", "k1"))
	r.append(2)
	rep, err := r.verify()
	if err != nil || rep.KeyedRows != 2 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	// Rotation: k2 signs, k1 still verifies.
	audit.Configure(testKeyring(t, "k2", "k1", "k2"))
	r.append(1)
	if rep, err = r.verify(); err != nil || rep.KeyedRows != 3 {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	// Without the key a keyed row cannot be checked.
	audit.Configure(nil)
	if _, err := r.verify(); !errors.Is(err, audit.ErrUnknownKey) {
		t.Fatalf("Verify = %v, want ErrUnknownKey", err)
	}
	// An unkeyed row after a keyed one is a downgrade.
	r.append(1)
	audit.Configure(testKeyring(t, "k2", "k1", "k2"))
	_, err = r.verify()
	wantBroken(t, err)
}

func TestKeyedRowCannotBeRecomputedWithoutTheKey(t *testing.T) {
	r := newChainRig(t, "audit-keyed-forge")
	audit.Configure(testKeyring(t, "k1", "k1"))
	r.append(2)
	// A writer without the key rewrites the tail as an unkeyed row.
	r.tamper("UPDATE audit_events SET hash_key_id = '' WHERE workspace_id = $1 AND chain_seq = 2", r.ws)
	_, err := r.verify()
	wantBroken(t, err)
}

func TestCheckpointDetectsTruncationAndRewrite(t *testing.T) {
	r := newChainRig(t, "audit-checkpoint")
	audit.Configure(testKeyring(t, "k1", "k1"))
	r.append(3)
	var cp audit.Checkpoint
	ctx := t.Context()
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		cp, err = audit.NewCheckpoint(ctx, tx, r.ws, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cp.ChainSeq != 3 || cp.MACAlg != audit.MACHMACSHA256 || cp.MAC == "" {
		t.Fatalf("checkpoint = %+v", cp)
	}
	check := func(c audit.Checkpoint) error {
		return r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := audit.VerifyCheckpoint(ctx, tx, c, audit.CheckpointOptions{})
			return err
		})
	}
	r.append(2) // growth after the checkpoint is fine
	if err := check(cp); err != nil {
		t.Fatal(err)
	}
	forged := cp
	forged.ChainSeq = 2
	if err := check(forged); !errors.Is(err, audit.ErrCheckpointSignature) {
		t.Fatalf("forged checkpoint = %v", err)
	}
	// Tail truncation verifies clean on its own, but not against the checkpoint.
	r.tamper("DELETE FROM audit_events WHERE workspace_id = $1 AND chain_seq >= 3", r.ws)
	if _, err := r.verify(); err != nil {
		t.Fatalf("truncated chain should still link: %v", err)
	}
	if err := check(cp); !errors.Is(err, audit.ErrCheckpointMismatch) {
		t.Fatalf("truncated = %v, want ErrCheckpointMismatch", err)
	}
}

func TestCheckpointDetectsUnkeyedRewrite(t *testing.T) {
	r := newChainRig(t, "audit-checkpoint-rw")
	r.append(2)
	var cp audit.Checkpoint
	ctx := t.Context()
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		cp, err = audit.NewCheckpoint(ctx, tx, r.ws, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cp.MACAlg != audit.MACNone {
		t.Fatalf("checkpoint = %+v", cp)
	}
	// Delete the head and append a replacement: the chain links, the
	// checkpointed hash is gone.
	r.tamper("DELETE FROM audit_events WHERE workspace_id = $1 AND chain_seq = 2", r.ws)
	r.append(1)
	err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.VerifyCheckpoint(ctx, tx, cp, audit.CheckpointOptions{})
		return err
	})
	if !errors.Is(err, audit.ErrCheckpointMismatch) {
		t.Fatalf("rewritten = %v, want ErrCheckpointMismatch", err)
	}
}

func TestNoRoleUpdatesAuditRows(t *testing.T) {
	r := newChainRig(t, "audit-guard")
	r.append(1)
	ctx := t.Context()
	// Even a superuser hits the trigger on UPDATE.
	if _, err := r.pool.Exec(ctx, "UPDATE audit_events SET actor = 'evil' WHERE workspace_id = $1", r.ws); err == nil {
		t.Fatal("superuser updated an audit row")
	}
	op := testutil.OpenOperator(t)
	for _, stmt := range []string{
		"UPDATE audit_events SET actor = 'evil' WHERE workspace_id = $1",
		"DELETE FROM audit_events WHERE workspace_id = $1",
	} {
		err := op.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt, r.ws)
			return err
		})
		if err == nil {
			t.Fatalf("operator ran %q", stmt)
		}
	}
	// Workspace teardown by a superuser still works.
	if _, err := r.pool.Exec(ctx, "DELETE FROM audit_events WHERE workspace_id = $1", r.ws); err != nil {
		t.Fatal(err)
	}
}

func TestSetupResolvesEnvReferences(t *testing.T) {
	t.Cleanup(func() { audit.Configure(nil) })
	key := strings.Repeat("s", 32)
	lookup := func(name string) string {
		if name == "AKF_TEST_AUDIT_KEY" {
			return key
		}
		return ""
	}
	cfg, err := config.Audit{HMACKeyRef: "env:AKF_TEST_AUDIT_KEY"}.Resolve(lookup)
	if err != nil || cfg.HMACKeyID != "k1" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if err := audit.Setup(audit.KeyConfig(cfg), lookup); err != nil {
		t.Fatal(err)
	}
	if err := audit.Setup(audit.KeyConfig{HMACKeyRef: "env:AKF_UNSET_AUDIT_KEY", HMACKeyID: "k1"}, lookup); err == nil {
		t.Fatal("an unset key reference was accepted")
	}
	short := func(string) string { return "short" }
	if err := audit.Setup(audit.KeyConfig(cfg), short); err == nil {
		t.Fatal("a short key was accepted")
	}
	if _, err := (config.Audit{HMACKeyRef: "plain-secret"}).Resolve(nil); err == nil {
		t.Fatal("a literal secret was accepted as a reference")
	}
	// A mounted key file works through the same resolver; its trailing
	// newline is not part of the key.
	path := filepath.Join(t.TempDir(), "audit.key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := audit.Setup(audit.KeyConfig{HMACKeyRef: "file:" + path, HMACKeyID: "k1"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := audit.Setup(audit.KeyConfig{HMACKeyRef: "oauth:AKF_TEST_AUDIT_KEY", HMACKeyID: "k1"}, lookup); err == nil {
		t.Fatal("an oauth reference was accepted for the audit key")
	}
}

// A verify key under the signing key's id must not replace the signing key.
func TestSetupRejectsVerifyKeyThatReplacesSigningKey(t *testing.T) {
	t.Cleanup(func() { audit.Configure(nil) })
	lookup := func(name string) string {
		switch name {
		case "AKF_TEST_AUDIT_KEY":
			return strings.Repeat("s", 32)
		case "AKF_TEST_OTHER_KEY":
			return strings.Repeat("o", 32)
		}
		return ""
	}
	conflict := audit.KeyConfig{
		HMACKeyRef:    "env:AKF_TEST_AUDIT_KEY",
		HMACKeyID:     "k1",
		VerifyKeyRefs: map[string]string{"k1": "env:AKF_TEST_OTHER_KEY"},
	}
	if err := audit.Setup(conflict, lookup); err == nil {
		t.Fatal("a verify key replaced the signing key")
	}
	same := conflict
	same.VerifyKeyRefs = map[string]string{"k1": "env:AKF_TEST_AUDIT_KEY", "k0": "env:AKF_TEST_OTHER_KEY"}
	if err := audit.Setup(same, lookup); err != nil {
		t.Fatalf("an identical reference was refused: %v", err)
	}
}

// While a key is configured an unsigned checkpoint is refused, so someone who
// can replace the checkpoint file but lacks the key cannot swap a signed head
// for an unsigned one naming a truncated chain. The explicit option accepts
// checkpoints taken before the key was set.
func TestUnsignedCheckpointIsRefusedWhileKeyed(t *testing.T) {
	r := newChainRig(t, "audit-checkpoint-unsigned")
	audit.Configure(nil)
	r.append(2)
	ctx := t.Context()
	var cp audit.Checkpoint
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		cp, err = audit.NewCheckpoint(ctx, tx, r.ws, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cp.MACAlg != audit.MACNone {
		t.Fatalf("checkpoint = %+v", cp)
	}
	check := func(opts audit.CheckpointOptions) error {
		return r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := audit.VerifyCheckpoint(ctx, tx, cp, opts)
			return err
		})
	}
	if err := check(audit.CheckpointOptions{}); err != nil {
		t.Fatalf("unkeyed process: %v", err)
	}
	audit.Configure(testKeyring(t, "k1", "k1"))
	t.Cleanup(func() { audit.Configure(nil) })
	if err := check(audit.CheckpointOptions{}); !errors.Is(err, audit.ErrUnsignedCheckpoint) {
		t.Fatalf("keyed process accepted an unsigned checkpoint: %v", err)
	}
	if err := check(audit.CheckpointOptions{AllowUnsigned: true}); err != nil {
		t.Fatalf("explicitly allowed: %v", err)
	}
}
