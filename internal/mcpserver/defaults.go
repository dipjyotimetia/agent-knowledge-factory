package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// A model does not keep run IDs, idempotency keys or release SHAs between
// calls, and invents them when a tool requires them, which defeats what they
// are for. The write tools default them here, on the server, from what the
// server already knows. A value the caller sends still wins.

// defaultTaskKind is the task kind of a report that names none.
const defaultTaskKind = "unspecified"

// defaultRun is the run a call belongs to when it names none: the stdio
// process (one agent session), or, on the stateless remote endpoint, the
// caller's actor and the UTC day. Two actors never share a default run.
func (h *handlers) defaultRun(who auth.Verified, now time.Time) string {
	if h.sessionRun != "" {
		return h.sessionRun
	}
	sum := sha256.Sum256([]byte(who.Principal.ActorID))
	return "mcp-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(sum[:])[:8]
}

// contentKey is an idempotency key derived from what a call says, so the same
// report sent twice is recorded once.
func contentKey(prefix string, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return prefix + "-" + hex.EncodeToString(h.Sum(nil))[:32]
}

func (h *handlers) defaultReport(who auth.Verified, in *reportIn) {
	if in.AgentRunID == "" {
		in.AgentRunID = h.defaultRun(who, h.clock())
	}
	if in.TaskKind == "" {
		in.TaskKind = defaultTaskKind
	}
	if in.ClientEventID == "" {
		in.ClientEventID = contentKey("auto", in.AgentRunID, in.Category, in.Summary, in.Observed, in.Expected)
	}
}

// activeRelease is the SHA of the workspace's published release, or "" when
// none is published or it cannot be read (the caller then gets the same
// unknown_release answer as for a wrong revision).
func (h *handlers) activeRelease(ctx context.Context, workspace string) string {
	lister, ok := h.retrieval.(Lister)
	if !ok {
		return ""
	}
	page, err := lister.List(ctx, workspace, retrieval.ListRequest{Limit: 1})
	if err != nil {
		return ""
	}
	return page.ReleaseSHA
}

// flagSequenceEpoch anchors the default sequence of a flag: seconds since it,
// so flags of one run keep the order they were sent in.
var flagSequenceEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (h *handlers) defaultFlag(who auth.Verified, in *flagIn) {
	now := h.clock().UTC()
	if in.RunID == "" {
		in.RunID = in.AgentRunID
	}
	if in.RunID == "" {
		in.RunID = h.defaultRun(who, now)
	}
	if in.OccurredAt == "" {
		in.OccurredAt = now.Truncate(time.Second).Format(time.RFC3339)
	}
	if in.Sequence == 0 {
		in.Sequence = int64(now.Sub(flagSequenceEpoch)/time.Second) % 1_000_000_000
	}
	if in.ClientEventID == "" {
		// One flag of a reason per run and minute: a retry is the same flag.
		in.ClientEventID = contentKey("flag", in.RunID, in.Reason, strings.TrimSuffix(now.Truncate(time.Minute).Format(time.RFC3339), "Z"))
	}
}

func (h *handlers) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}
