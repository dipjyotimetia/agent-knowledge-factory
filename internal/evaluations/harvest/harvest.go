// Package harvest turns the workspace's own query log into candidate
// retrieval benchmark cases. A ranking change needs a held-out gain before it
// is turned on (ADR 0006, ADR 0011), and the hand-labelled banking dataset is
// small. The queries agents actually ask are already recorded, redacted, in
// query_logs; the items they then report using are recorded as knowledge.used
// experience links. A query whose returned item the same actor used soon
// after is a labelled case: the used item is relevant.
//
// Harvesting is an operator action that writes a file for review. It changes
// no table, gates nothing and never adds a case to a release gate by itself.
// A query that was redacted is withheld. A query that returned nothing is
// listed separately as unlabelled, for a person to label.
package harvest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Defaults and bounds.
const (
	DefaultWindow       = 30 * time.Minute
	MaxWindow           = 24 * time.Hour
	DefaultLimit        = 5000
	MaxLimit            = 50000
	DefaultHeldOutEvery = 3
	maxRelevant         = 10
)

// Options bound one harvest.
type Options struct {
	Since, Until time.Time
	// Window is how long after a query a knowledge.used link still labels it.
	Window time.Duration
	// Limit bounds the query log rows read.
	Limit int
	// HeldOutEvery puts one case in HeldOutEvery on the held-out split, by a
	// digest of the query, so the same query always lands on the same split.
	HeldOutEvery int
	// MinSupport is the number of distinct actors whose use must label a
	// query. Default 1.
	MinSupport int
}

// Unlabelled is a query that returned nothing, for a person to label.
type Unlabelled struct {
	ID     string `json:"id"`
	Query  string `json:"query"`
	Asked  int    `json:"asked"`
	Actors int    `json:"actors"`
}

// File is what a harvest writes: candidate cases in the benchmark case
// format, and the unlabelled misses. It is a draft for review, not a
// benchmark: it names no corpus.
type File struct {
	Version     int    `json:"version"`
	Workspace   string `json:"workspace"`
	Since       string `json:"since"`
	Until       string `json:"until"`
	Read        int    `json:"read"`
	Withheld    int    `json:"withheld"`
	Unsupported int    `json:"unsupported"`
	// UsesTruncated reports that more knowledge.used links matched than one
	// harvest reads: some queries may be missing labels.
	UsesTruncated bool                        `json:"uses_truncated,omitempty"`
	Cases         []evaluations.BenchmarkCase `json:"cases"`
	Unlabelled    []Unlabelled                `json:"unlabelled"`
}

// ErrInvalid is returned for options that could not bound a harvest.
var ErrInvalid = errors.New("invalid harvest options")

func (o Options) normalize(now time.Time) (Options, error) {
	if o.Until.IsZero() {
		o.Until = now
	}
	if o.Since.IsZero() {
		o.Since = o.Until.Add(-30 * 24 * time.Hour)
	}
	if !o.Since.Before(o.Until) {
		return o, fmt.Errorf("%w: since must be before until", ErrInvalid)
	}
	if o.Window == 0 {
		o.Window = DefaultWindow
	}
	if o.Window < 0 || o.Window > MaxWindow {
		return o, fmt.Errorf("%w: window must be at most %s", ErrInvalid, MaxWindow)
	}
	if o.Limit == 0 {
		o.Limit = DefaultLimit
	}
	if o.Limit < 0 || o.Limit > MaxLimit {
		return o, fmt.Errorf("%w: limit must be 1..%d", ErrInvalid, MaxLimit)
	}
	if o.HeldOutEvery == 0 {
		o.HeldOutEvery = DefaultHeldOutEvery
	}
	if o.HeldOutEvery < 2 || o.HeldOutEvery > 10 {
		return o, fmt.Errorf("%w: held-out-every must be 2..10", ErrInvalid)
	}
	if o.MinSupport == 0 {
		o.MinSupport = 1
	}
	if o.MinSupport < 1 || o.MinSupport > 100 {
		return o, fmt.Errorf("%w: min-support must be 1..100", ErrInvalid)
	}
	return o, nil
}

// row is one query log entry with the items its actor used afterwards.
type row struct {
	query  string
	count  int
	actor  string
	used   []string
	logged time.Time
}

// harvestSQL reads search and context queries in the range with the items
// each returned. The items its own actor then reported using come from
// internal/experience (ADR 0023 §4) and are matched in attach: only a
// returned item counts, so a case never labels an item the query did not
// find.
const harvestSQL = `
	SELECT q.query_redacted, q.result_count, q.actor, q.created_at, q.item_uris
	FROM query_logs q
	WHERE q.workspace_id = $1 AND q.operation IN ('search', 'context') AND q.actor <> ''
	  AND q.created_at >= $2 AND q.created_at < $3
	ORDER BY q.created_at, q.id
	LIMIT $4`

// maxUses bounds the knowledge.used links read for one harvest. Past it the
// file says so, and later queries may go unlabelled rather than mislabelled.
const maxUses = 200000

// logged is one query log row before its uses are attached.
type logged struct {
	row
	returned []string
}

// attach sets each row's used items: the distinct returned items its own
// actor reported using in [logged, logged+window), sorted.
func attach(rows []logged, uses []experience.KnowledgeUse, window time.Duration) []row {
	byKey := map[[2]string][]time.Time{}
	for _, u := range uses {
		k := [2]string{u.Actor, u.URI}
		byKey[k] = append(byKey[k], u.At)
	}
	out := make([]row, 0, len(rows))
	for _, r := range rows {
		x := r.row
		x.used = nil
		seen := map[string]bool{}
		for _, uri := range r.returned {
			if seen[uri] {
				continue
			}
			seen[uri] = true
			for _, at := range byKey[[2]string{r.actor, uri}] {
				if !at.Before(r.logged) && at.Before(r.logged.Add(window)) {
					x.used = append(x.used, uri)
					break
				}
			}
		}
		slices.Sort(x.used)
		out = append(out, x)
	}
	return out
}

// Harvest reads the query log of one workspace in one REPEATABLE READ
// transaction and returns the candidate cases. It writes nothing.
func Harvest(ctx context.Context, db *postgres.DB, workspace string, opt Options) (File, error) {
	opt, err := opt.normalize(time.Now().UTC())
	if err != nil {
		return File{}, err
	}
	var rows []row
	truncated := false
	err = db.WithWorkspaceRead(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		r, err := tx.Query(ctx, harvestSQL, workspace, opt.Since, opt.Until, opt.Limit)
		if err != nil {
			return err
		}
		var logs []logged
		uris := map[string]bool{}
		for r.Next() {
			var x logged
			if err := r.Scan(&x.query, &x.count, &x.actor, &x.logged, &x.returned); err != nil {
				r.Close()
				return err
			}
			for _, u := range x.returned {
				uris[u] = true
			}
			logs = append(logs, x)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
		uses, cut, err := experience.KnowledgeUses(ctx, tx, workspace, slices.Sorted(maps.Keys(uris)), opt.Since, opt.Until.Add(opt.Window), maxUses)
		if err != nil {
			return err
		}
		truncated = cut
		rows = attach(logs, uses, opt.Window)
		return nil
	})
	if err != nil {
		return File{}, fmt.Errorf("harvest query log: %w", err)
	}
	f := Build(rows, opt)
	f.UsesTruncated = truncated
	f.Workspace = workspace
	f.Since, f.Until = opt.Since.UTC().Format(time.RFC3339), opt.Until.UTC().Format(time.RFC3339)
	return f, nil
}

// Build folds query log rows into cases. It is pure, so the labelling rule
// is tested without a database. Queries are grouped by their normalised
// text; a group is a case when at least MinSupport distinct actors used a
// returned item, and its relevant items are those used, most used first.
func Build(rows []row, opt Options) File {
	f := File{Version: 1, Read: len(rows), Cases: []evaluations.BenchmarkCase{}, Unlabelled: []Unlabelled{}}
	type group struct {
		query     string
		asked     int
		empty     int
		actors    map[string]bool
		users     map[string]bool
		uses      map[string]int
		firstSeen time.Time
	}
	groups := map[string]*group{}
	var order []string
	for _, r := range rows {
		q := normalize(r.query)
		if q == "" || withheld(q) {
			f.Withheld++
			continue
		}
		key := strings.ToLower(q)
		g, ok := groups[key]
		if !ok {
			g = &group{query: q, actors: map[string]bool{}, users: map[string]bool{}, uses: map[string]int{}, firstSeen: r.logged}
			groups[key] = g
			order = append(order, key)
		}
		g.asked++
		g.actors[r.actor] = true
		if r.count == 0 {
			g.empty++
		}
		if len(r.used) > 0 {
			g.users[r.actor] = true
		}
		for _, u := range r.used {
			g.uses[u]++
		}
	}
	for _, key := range order {
		g := groups[key]
		id := caseID(key)
		switch {
		case len(g.users) >= opt.MinSupport:
			relevant := make([]string, 0, len(g.uses))
			for u := range g.uses {
				relevant = append(relevant, u)
			}
			slices.SortFunc(relevant, func(a, b string) int {
				if g.uses[a] != g.uses[b] {
					return g.uses[b] - g.uses[a]
				}
				return strings.Compare(a, b)
			})
			if len(relevant) > maxRelevant {
				relevant = relevant[:maxRelevant]
			}
			f.Cases = append(f.Cases, evaluations.BenchmarkCase{
				ID: id, Split: split(key, opt.HeldOutEvery), Kind: evaluations.KindObserved, Query: g.query,
				Relevant: relevant, Forbidden: []string{},
			})
		case g.empty == g.asked:
			f.Unlabelled = append(f.Unlabelled, Unlabelled{ID: id, Query: g.query, Asked: g.asked, Actors: len(g.actors)})
		default:
			f.Unsupported++
		}
	}
	return f
}

func normalize(q string) string { return strings.Join(strings.Fields(q), " ") }

// withheld reports a query the log redacted (policy.Redact writes
// [redacted], policy.RedactPII writes [redacted-<kind>]), or one that still
// holds a secret or personal data by today's rules: it is never a case.
func withheld(q string) bool {
	return strings.Contains(q, "[redacted") || policy.Redact(q) != q || policy.RedactPII(q) != q
}

func caseID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "observed-" + hex.EncodeToString(sum[:6])
}

func split(key string, every int) string {
	sum := sha256.Sum256([]byte("split:" + key))
	if int(sum[0])%every == 0 {
		return evaluations.SplitHeldOut
	}
	return evaluations.SplitDev
}
