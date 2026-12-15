// Package probe is the advisory contradiction probe. The claim scan
// (internal/governance, internal/knowledge/claims) finds conflicts between
// typed claims only, by an explicit rule. Two approved sections can still
// disagree in prose that no claim extracts. The probe samples what retrieval
// actually serves for a set of queries, asks a judge whether two sections of
// different items contradict each other on a fact the query bears on, and
// reports the rate with a confidence interval and the pairs it found.
//
// The output is data for the owner. Nothing here resolves, withdraws, ranks,
// serves or edits anything, and no verdict reaches an agent. Verdicts are
// cached by the content digests of the two sections, the judge and the prompt
// version, so the same two texts are judged once. Model calls happen only
// when an operator runs the probe with the curator's model opt-in.
package probe

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Verdicts and severities a judge returns.
const (
	VerdictConsistent  = "consistent"
	VerdictContradicts = "contradicts"
	VerdictUnclear     = "unclear"

	SeverityLow    = "low"
	SeverityMedium = "medium"
	SeverityHigh   = "high"
)

// Bounds of one run.
const (
	DefaultMaxPairs    = 50
	MaxMaxPairs        = 500
	MaxQueries         = 200
	DefaultTokenBudget = 2000
	// DefaultFloor is the least confidence a contradicts verdict needs to be
	// reported as a finding.
	DefaultFloor = 0.7
	// MaxPassageBytes bounds the text of one passage sent to a judge.
	MaxPassageBytes = 4000
)

// Passage is one section a judge compares.
type Passage struct {
	URI         string
	Title       string
	HeadingPath string
	Text        string
}

// Verdict is a judge's answer for one pair.
type Verdict struct {
	Verdict    string
	Severity   string
	Confidence float64
}

func (v Verdict) valid() bool {
	if !(v.Confidence >= 0 && v.Confidence <= 1) {
		return false
	}
	switch v.Verdict {
	case VerdictContradicts:
		return v.Severity == SeverityLow || v.Severity == SeverityMedium || v.Severity == SeverityHigh
	case VerdictConsistent, VerdictUnclear:
		return v.Severity == ""
	}
	return false
}

// Judge decides whether two passages contradict each other on a fact the
// query bears on. Name and PromptVersion are part of the cache key.
type Judge interface {
	Name() string
	PromptVersion() string
	Judge(ctx context.Context, query string, a, b Passage) (Verdict, error)
}

// Probe runs the contradiction probe over one workspace's active release.
type Probe struct {
	DB        *postgres.DB
	Workspace string
	Engine    retrieval.Engine
	// Source is the published source of the workspace. The probe reads it
	// without recording its queries in the query log.
	Source      retrieval.Source
	Judge       Judge
	MaxPairs    int
	TokenBudget int
	Floor       float64
}

// Finding is a pair the judge found contradictory with at least Floor
// confidence.
type Finding struct {
	Query       string  `json:"query"`
	URIA        string  `json:"uri_a"`
	SectionA    string  `json:"section_a"`
	URIB        string  `json:"uri_b"`
	SectionB    string  `json:"section_b"`
	Severity    string  `json:"severity"`
	Confidence  float64 `json:"confidence"`
	Cached      bool    `json:"cached"`
	ReleaseSHA  string  `json:"release_sha"`
	PromptVer   string  `json:"prompt_version"`
	JudgeName   string  `json:"judge"`
	DigestPairA string  `json:"digest_a"`
	DigestPairB string  `json:"digest_b"`
}

// HotItem is an item that appears in more than one finding.
type HotItem struct {
	URI      string `json:"uri"`
	Findings int    `json:"findings"`
}

// Report is the result of one run. Rate is the share of judged pairs with a
// reported finding; CILow and CIHigh are its Wilson 95% interval.
type Report struct {
	ReleaseSHA     string         `json:"release_sha"`
	Judge          string         `json:"judge"`
	PromptVersion  string         `json:"prompt_version"`
	Queries        int            `json:"queries"`
	Pairs          int            `json:"pairs"`
	CacheHits      int            `json:"cache_hits"`
	Judged         int            `json:"judged"`
	JudgeErrors    int            `json:"judge_errors"`
	Unclear        int            `json:"unclear"`
	Contradictions int            `json:"contradictions"`
	BelowFloor     int            `json:"below_floor"`
	Rate           float64        `json:"rate"`
	CILow          float64        `json:"ci_low"`
	CIHigh         float64        `json:"ci_high"`
	BySeverity     map[string]int `json:"by_severity"`
	Findings       []Finding      `json:"findings"`
	HotItems       []HotItem      `json:"hot_items"`
	Truncated      bool           `json:"truncated"`
}

// ErrInvalid is returned for a probe that could not run within its bounds.
var ErrInvalid = errors.New("invalid contradiction probe")

// noRecord reads through a source without writing the query log, so probe
// queries never look like agent reads (or harvested cases).
type noRecord struct{ retrieval.Source }

func (noRecord) Record(context.Context, index.ReadLog) error { return nil }

type pair struct {
	query      string
	a, b       retrieval.ContextItem
	da, db     string
	releaseSHA string
}

// Run probes the given queries. A judge error on one pair is counted and the
// run goes on; a database or retrieval error ends it.
func (p Probe) Run(ctx context.Context, queries []string) (Report, error) {
	if p.DB == nil || p.Workspace == "" || p.Source == nil || p.Judge == nil {
		return Report{}, fmt.Errorf("%w: database, workspace, source and judge are required", ErrInvalid)
	}
	if len(queries) == 0 || len(queries) > MaxQueries {
		return Report{}, fmt.Errorf("%w: 1..%d queries", ErrInvalid, MaxQueries)
	}
	maxPairs := p.MaxPairs
	if maxPairs == 0 {
		maxPairs = DefaultMaxPairs
	}
	if maxPairs < 1 || maxPairs > MaxMaxPairs {
		return Report{}, fmt.Errorf("%w: max pairs must be 1..%d", ErrInvalid, MaxMaxPairs)
	}
	floor := p.Floor
	if floor == 0 {
		floor = DefaultFloor
	}
	if !(floor > 0 && floor <= 1) {
		return Report{}, fmt.Errorf("%w: floor must be in (0, 1]", ErrInvalid)
	}
	budget := p.TokenBudget
	if budget == 0 {
		budget = DefaultTokenBudget
	}
	rep := Report{Judge: p.Judge.Name(), PromptVersion: p.Judge.PromptVersion(), BySeverity: map[string]int{}, Findings: []Finding{}, HotItems: []HotItem{}}
	src := noRecord{p.Source}
	var pairs []pair
	seen := map[[2]string]bool{}
	for _, q := range queries {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		rep.Queries++
		b, err := p.Engine.Context(ctx, src, retrieval.ContextRequest{Query: q, TokenBudget: budget})
		if err != nil {
			var invalid *retrieval.InvalidError
			if errors.As(err, &invalid) {
				continue
			}
			return Report{}, fmt.Errorf("probe context: %w", err)
		}
		if rep.ReleaseSHA == "" {
			rep.ReleaseSHA = b.ReleaseSHA
		}
		items := slices.DeleteFunc(slices.Clone(b.Items), func(it retrieval.ContextItem) bool {
			return it.Reason == retrieval.ReasonStandard || strings.TrimSpace(it.Text) == ""
		})
		for i := range items {
			for j := i + 1; j < len(items); j++ {
				a, c := items[i], items[j]
				if a.URI == c.URI {
					continue
				}
				da, dc := sections.Digest(a.Text), sections.Digest(c.Text)
				if da == dc {
					continue
				}
				if dc < da {
					a, c, da, dc = c, a, dc, da
				}
				key := [2]string{da, dc}
				if seen[key] {
					continue
				}
				seen[key] = true
				if len(pairs) == maxPairs {
					rep.Truncated = true
					continue
				}
				pairs = append(pairs, pair{query: q, a: a, b: c, da: da, db: dc, releaseSHA: b.ReleaseSHA})
			}
		}
	}
	rep.Pairs = len(pairs)
	hot := map[string]int{}
	decided := 0
	for _, pr := range pairs {
		v, cached, err := p.cached(ctx, pr.da, pr.db)
		if err != nil {
			return Report{}, err
		}
		if cached {
			rep.CacheHits++
		} else {
			v, err = p.Judge.Judge(ctx, pr.query, passage(pr.a), passage(pr.b))
			if err := ctx.Err(); err != nil {
				return Report{}, err
			}
			if err != nil || !v.valid() {
				rep.JudgeErrors++
				continue
			}
			rep.Judged++
			if err := p.store(ctx, pr.da, pr.db, v); err != nil {
				return Report{}, err
			}
		}
		decided++
		switch {
		case v.Verdict == VerdictUnclear:
			rep.Unclear++
		case v.Verdict == VerdictContradicts && v.Confidence < floor:
			rep.BelowFloor++
		case v.Verdict == VerdictContradicts:
			rep.Contradictions++
			rep.BySeverity[v.Severity]++
			hot[pr.a.URI]++
			hot[pr.b.URI]++
			rep.Findings = append(rep.Findings, Finding{
				Query: pr.query, URIA: pr.a.URI, SectionA: pr.a.SectionID, URIB: pr.b.URI, SectionB: pr.b.SectionID,
				Severity: v.Severity, Confidence: round3(v.Confidence), Cached: cached, ReleaseSHA: pr.releaseSHA,
				PromptVer: rep.PromptVersion, JudgeName: rep.Judge, DigestPairA: pr.da, DigestPairB: pr.db,
			})
		}
	}
	rep.Rate, rep.CILow, rep.CIHigh = wilson(rep.Contradictions, decided)
	for uri, n := range hot {
		if n > 1 {
			rep.HotItems = append(rep.HotItems, HotItem{URI: uri, Findings: n})
		}
	}
	slices.SortFunc(rep.HotItems, func(a, b HotItem) int {
		if a.Findings != b.Findings {
			return b.Findings - a.Findings
		}
		return strings.Compare(a.URI, b.URI)
	})
	slices.SortStableFunc(rep.Findings, func(a, b Finding) int { return severityRank(b.Severity) - severityRank(a.Severity) })
	return rep, nil
}

func passage(it retrieval.ContextItem) Passage {
	text := it.Text
	if len(text) > MaxPassageBytes {
		text = text[:MaxPassageBytes]
	}
	return Passage{URI: it.URI, Title: it.Title, HeadingPath: it.HeadingPath, Text: text}
}

func (p Probe) cached(ctx context.Context, da, db string) (Verdict, bool, error) {
	var v Verdict
	var conf float32
	err := p.DB.WithWorkspace(ctx, p.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT verdict, severity, confidence FROM contradiction_verdicts
			WHERE workspace_id=$1 AND digest_a=$2 AND digest_b=$3 AND judge=$4 AND prompt_version=$5`,
			p.Workspace, da, db, p.Judge.Name(), p.Judge.PromptVersion()).Scan(&v.Verdict, &v.Severity, &conf)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Verdict{}, false, nil
	case err != nil:
		return Verdict{}, false, fmt.Errorf("read verdict: %w", err)
	}
	v.Confidence = float64(conf)
	return v, true, nil
}

func (p Probe) store(ctx context.Context, da, db string, v Verdict) error {
	err := p.DB.WithWorkspace(ctx, p.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO contradiction_verdicts(workspace_id,digest_a,digest_b,judge,prompt_version,verdict,severity,confidence)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			p.Workspace, da, db, p.Judge.Name(), p.Judge.PromptVersion(), v.Verdict, v.Severity, float32(v.Confidence))
		return err
	})
	if err != nil {
		return fmt.Errorf("store verdict: %w", err)
	}
	return nil
}

// wilson is the share k/n with its Wilson score 95% interval. n of 0 gives
// zeros.
func wilson(k, n int) (rate, low, high float64) {
	if n == 0 {
		return 0, 0, 0
	}
	const z = 1.959963984540054
	fn, p := float64(n), float64(k)/float64(n)
	den := 1 + z*z/fn
	centre := (p + z*z/(2*fn)) / den
	half := z * math.Sqrt(p*(1-p)/fn+z*z/(4*fn*fn)) / den
	return round3(p), round3(max(0, centre-half)), round3(min(1, centre+half))
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

func severityRank(s string) int {
	switch s {
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	}
	return 0
}
