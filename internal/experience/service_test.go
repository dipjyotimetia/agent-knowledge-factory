package experience_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/jackc/pgx/v5"
)

// Test26EDisabledAndFailClosed: ingestion is off by default, and a missing
// store, a non-agent credential or a missing actor accepts nothing.
func Test26EDisabledAndFailClosed(t *testing.T) {
	r := newRig(t, config.Experience{})
	body := batch(t, runEvents("d", "run-d")...)
	ctx := context.Background()
	if _, err := r.svc.IngestNative(ctx, r.agent("qe"), body); !errors.Is(err, experience.ErrDisabled) {
		t.Fatalf("disabled default: %v", err)
	}
	if r.svc.Enabled() {
		t.Fatal("ingestion enabled by default")
	}
	noStore := &experience.Service{Config: config.Experience{Enabled: true}}
	if _, err := noStore.IngestNative(ctx, r.agent("qe"), body); !errors.Is(err, experience.ErrDisabled) {
		t.Fatalf("missing store: %v", err)
	}
	var nilSvc *experience.Service
	if nilSvc.Enabled() {
		t.Fatal("nil service enabled")
	}
	on := newRig(t, enabled())
	for name, principal := range map[string]auth.Principal{
		"curator":  {WorkspaceID: on.ws, Role: auth.RoleCurator, ActorID: "qe"},
		"reviewer": {WorkspaceID: on.ws, Role: auth.RoleReviewer, ActorID: "qe"},
	} {
		if _, err := on.svc.IngestNative(ctx, principal, body); !errors.Is(err, experience.ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, actor := range map[string]string{"legacy token without actor": "", "invalid actor": "bad actor!"} {
		if _, err := on.svc.IngestNative(ctx, on.agent(actor), body); !errors.Is(err, experience.ErrActorRequired) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if on.count(t, "experience_events") != 0 || on.count(t, "ingestion_receipts") != 0 {
		t.Fatal("a refused request stored rows")
	}
	// The workspace comes from the principal. A workspace that does not exist
	// is unavailable, not silently created.
	ghost := auth.Principal{WorkspaceID: "ghost-" + on.ws, Role: auth.RoleAgent, ActorID: "qe"}
	if _, err := on.svc.IngestNative(ctx, ghost, body); !errors.Is(err, experience.ErrUnavailable) {
		t.Fatalf("unknown workspace: %v", err)
	}
}

// Test26EBatchErrorsAndPartialProcessing documents the batch contract: an
// invalid envelope rejects the whole batch; invalid events inside a valid
// envelope are rejected individually and the valid events persist atomically.
func Test26EBatchErrorsAndPartialProcessing(t *testing.T) {
	cfg := enabled()
	cfg.MaxEventsPerBatch = 3
	cfg.MaxBatchBytes = 4096
	r := newRig(t, cfg)
	ctx := context.Background()
	events := runEvents("p", "run-p")
	if _, err := r.svc.IngestNative(ctx, r.agent("qe"), batch(t, events...)); !errors.Is(err, experience.ErrTooMany) {
		t.Fatalf("over event limit: %v", err)
	}
	big := runEvents("big", "run-big")[0]
	big["task_kind"] = strings.Repeat("k", 5000)
	if _, err := r.svc.IngestNative(ctx, r.agent("qe"), batch(t, big)); !errors.Is(err, experience.ErrTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
	for name, body := range map[string]string{"not json": `{`, "wrong shape": `[]`, "wrong version": `{"schema_version":3,"events":[{}]}`} {
		if _, err := r.svc.IngestNative(ctx, r.agent("qe"), []byte(body)); !errors.Is(err, experience.ErrBatchInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if r.count(t, "ingestion_receipts") != 0 {
		t.Fatal("a rejected envelope stored receipts")
	}
	invalid := map[string]any{"schema_version": 1, "client_event_id": "bad", "run_id": "run-p", "event_type": "nope", "occurred_at": "2026-11-02T11:00:00Z", "sequence": 0}
	res := r.ingest(t, "qe", events[0], invalid, events[1])
	if got := statuses(res); got[0] != experience.StatusAccepted || got[1] != experience.StatusRejected || got[2] != experience.StatusAccepted {
		t.Fatalf("partial = %v", got)
	}
	if res.Receipts[1].Reason != experience.ReasonInvalidField || res.Receipts[1].EventID != "" {
		t.Fatalf("rejected receipt = %+v", res.Receipts[1])
	}
	if r.count(t, "experience_events") != 2 || r.count(t, "ingestion_receipts") != 3 {
		t.Fatalf("rows: events=%d receipts=%d", r.count(t, "experience_events"), r.count(t, "ingestion_receipts"))
	}
	// A corrected resubmission of the rejected event is accepted: rejection
	// does not reserve the idempotency key.
	invalid["event_type"] = "run.started"
	if got := r.ingest(t, "qe", invalid); got.Receipts[0].Status != experience.StatusAccepted {
		t.Fatalf("corrected event = %+v", got.Receipts[0])
	}
	m := r.svc.Metrics()
	if m.Accepted != 3 || m.Rejected != 1 || m.RejectedByReason["invalid_field"] != 1 {
		t.Fatalf("metrics = %+v", m)
	}
}

// Test26AEndToEndNativeAndOTel stores the banking fixtures through both paths
// and compares the persisted summaries.
func Test26AEndToEndNativeAndOTel(t *testing.T) {
	ctx := context.Background()
	native := newRig(t, enabled())
	if res, err := native.svc.IngestNative(ctx, native.agent("banking-qe"), fixture(t, "native-batch.json")); err != nil || !allStatus(res, experience.StatusAccepted) {
		t.Fatalf("native: %v %v", err, res)
	}
	otel := newRig(t, enabled())
	envelopes, _, err := experience.FromOTelJSON(fixture(t, "otel-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	events, err := experience.EncodeEnvelopes(envelopes)
	if err != nil {
		t.Fatal(err)
	}
	res, err := otel.svc.Import(ctx, experience.Import{WorkspaceID: otel.ws, OperatorActor: "operator", Source: experience.SourceOTelJSON,
		Owners: map[string]string{"run-qe-1": "banking-qe"}, Events: events})
	if err != nil || !allStatus(res, experience.StatusAccepted) {
		t.Fatalf("otel: %v %v", err, res)
	}
	a, err := native.svc.Store.GetRun(ctx, native.ws, "run-qe-1", "banking-qe")
	if err != nil {
		t.Fatal(err)
	}
	b, err := otel.svc.Store.GetRun(ctx, otel.ws, "run-qe-1", "banking-qe")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*experience.Summary{&a, &b} {
		s.WorkspaceID, s.CreatedAt, s.UpdatedAt, s.ExpiresAt = "", time.Time{}, time.Time{}, time.Time{}
		s.FirstReceivedAt, s.LastReceivedAt = time.Time{}, time.Time{}
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("persisted summaries differ:\n%+v\n%+v", a, b)
	}
	if a.Outcome != experience.OutcomeUnknown || a.EventCount != 5 || a.Status != "completed" {
		t.Fatalf("summary = %+v", a)
	}
	// The OTel path records its source on the event.
	events2, err := otel.svc.Store.ListEvents(ctx, otel.ws, experience.Cursor{}, 100, experience.EventFilter{})
	if err != nil || len(events2) != 5 || events2[0].Source != experience.SourceOTelJSON || events2[0].OperatorActor != "operator" {
		t.Fatalf("otel events = %+v %v", events2, err)
	}
}

// Test26EOperatorImport: the operator import binds every run to a delegated
// owner, rejects unmapped runs, is audited, is idempotent and does not use the
// per-actor quota.
func Test26EOperatorImport(t *testing.T) {
	cfg := enabled()
	cfg.RateEventsPerMinute = 2
	r := newRig(t, cfg)
	ctx := context.Background()
	events, err := experience.EncodeEnvelopes(nil)
	if err != nil {
		t.Fatal(err)
	}
	mapped, other := runEvents("m", "run-mapped"), runEvents("u", "run-unmapped")
	for _, ev := range append(mapped, other...) {
		raw, _ := json.Marshal(ev)
		events = append(events, raw)
	}
	in := experience.Import{WorkspaceID: r.ws, OperatorActor: "operator", Source: experience.SourceNative,
		Owners: map[string]string{"run-mapped": "owner"}, Events: events}
	res, err := r.svc.Import(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	accepted, duplicate, rejected := res.Counts()
	if accepted != 4 || rejected != 4 || duplicate != 0 || len(res.Receipts) != 8 {
		t.Fatalf("counts = %d/%d/%d", accepted, duplicate, rejected)
	}
	for _, receipt := range res.Receipts[4:] {
		if receipt.Reason != experience.ReasonOwnerUnmapped {
			t.Fatalf("receipt = %+v", receipt)
		}
	}
	sum, err := r.svc.Store.GetRun(ctx, r.ws, "run-mapped", "owner")
	if err != nil || sum.ActorID != "owner" {
		t.Fatalf("delegated ownership: %+v %v", sum, err)
	}
	if _, err := r.svc.Store.GetRun(ctx, r.ws, "run-mapped", "operator"); !errors.Is(err, experience.ErrNotFound) {
		t.Fatal("operator owns the delegated run")
	}
	again, err := r.svc.Import(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if a, d, _ := again.Counts(); a != 0 || d != 4 {
		t.Fatalf("re-import = %d accepted %d duplicate", a, d)
	}
	var actions []string
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := audit.Verify(ctx, tx, r.ws); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT action||':'||actor FROM audit_events WHERE workspace_id=$1 ORDER BY chain_seq`, r.ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			actions = append(actions, s)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 || actions[0] != "experience-import:operator" {
		t.Fatalf("audit = %v", actions)
	}
	if _, err := (&experience.Service{}).Import(ctx, in); !errors.Is(err, experience.ErrDisabled) {
		t.Fatalf("disabled import: %v", err)
	}
	in.OperatorActor = ""
	if _, err := r.svc.Import(ctx, in); !errors.Is(err, experience.ErrActorRequired) {
		t.Fatalf("anonymous import: %v", err)
	}
}
