package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

func newSearch(g *globals) *cobra.Command {
	var itemType, revision, format string
	var limit int
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search the published knowledge index",
		Long: `Search the active release as an agent would. Only approved, served items come
back. Use "kfactory explain" to see why an item is missing.`,
		Example: `  kfactory search "settlement cutoff"
  kfactory search "settlement cutoff" --type skill --limit 3 --format json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			hits, err := svc.Published().SearchRevision(cmd.Context(), id, args[0], itemType, limit, revision)
			if err != nil {
				return err
			}
			if hits == nil {
				hits = []index.Hit{}
			}
			return emit(cmd, format, map[string]any{"hits": hits}, func(w io.Writer) error {
				if len(hits) == 0 {
					_, err := fmt.Fprintln(w, "no results")
					return err
				}
				rows := make([][]string, len(hits))
				for i, hit := range hits {
					rows[i] = []string{hit.URI, hit.Revision, hit.Title}
				}
				return printTable(w, []string{"URI", "REVISION", "TITLE"}, rows)
			})
		},
	}
	cmd.Flags().StringVar(&revision, "revision", "", "search only if this Git SHA is the active release")
	enumFlag(cmd, &itemType, "type", "", "only this type", "concept", "skill")
	cmd.Flags().IntVar(&limit, "limit", 10, "maximum results")
	formatFlag(cmd, &format)
	return cmd
}

// newExplain traces one query against the active release and reports the
// first ranking stage that lost the target item, or its rank. It is an
// operator diagnostic: it prints the ranker's raw features, which no agent
// surface returns, and records nothing in the query log.
func newExplain(g *globals) *cobra.Command {
	var target, itemType, domainName, task, format string
	var limit int
	cmd := &cobra.Command{
		Use:   "explain <query> --target <uri>",
		Short: "Explain why a knowledge item does or does not come back for a query",
		Long: `Trace one query against the active release and report the first ranking stage
that lost the target item, or its rank. The query is not logged.`,
		Example: `  kfactory explain "settlement window cutoff" --target kb://payments/late-batches --limit 5`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			ranking, err := retrieval.FromEnv(os.Getenv)
			if err != nil {
				return fmt.Errorf("search configuration: %w", err)
			}
			engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
			if err != nil {
				return fmt.Errorf("embeddings: %w", err)
			}
			x, err := engine.Explain(cmd.Context(), retrieval.PublishedSource(svc, id), retrieval.ExplainRequest{
				Query: args[0], Target: target, Type: itemType, Domain: domainName, TaskKind: task, Limit: limit})
			if err != nil {
				return err
			}
			return emit(cmd, format, x, nil)
		},
	}
	cmd.Flags().StringVar(&target, "target", "", "kb:// URI of the item expected in the results")
	enumFlag(cmd, &itemType, "type", "", "only this type", "concept", "skill", "data-access")
	cmd.Flags().StringVar(&domainName, "domain", "", "knowledge domain")
	enumFlag(cmd, &task, "task-kind", "", "task the query serves", "answer", "procedure", "data-access")
	cmd.Flags().IntVar(&limit, "limit", retrieval.DefaultLimit, "result limit the query is judged against")
	formatFlag(cmd, &format)
	required(cmd, "target")
	return cmd
}

func newIndexCmd(g *globals) *cobra.Command {
	var sha, format string
	var bootstrap, run bool
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Queue validation of the approved tree for publication",
		Long: `Queue a release of the approved tree: the default branch, or the folder in
local mode. factory-worker validates it and, unless publication is held,
promotes it. --run syncs the sources and does that work here, for local mode,
which has no worker.

A new workspace starts held. Queue its first release with --bootstrap, inspect
it with "kfactory publication status", then run "kfactory publication resume".`,
		Example: `  kfactory index
  kfactory index --bootstrap --run   # first release in local mode`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			if id != cfg.Workspace.ID {
				return publication.ErrIdentity
			}
			if cfg.DatabaseURL == "" {
				return errNoDatabase
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			svc, _, err := runtime.NewIndex(cfg, db, os.Getenv)
			if err != nil {
				return err
			}
			releases, err := runtime.NewPublication(cfg, db, svc, os.Getenv)
			if err != nil {
				return err
			}
			trigger := "operator"
			if bootstrap {
				trigger = "bootstrap"
			}
			op, err := releases.RequestRelease(cmd.Context(), publication.Request{Trigger: trigger, ObservedSHA: sha})
			if err != nil {
				return err
			}
			view := indexView{OperationID: op}
			if run {
				if view.Run, err = runIndex(cmd.Context(), runtime.NewSyncer(cfg, db, os.Getenv), releases); err != nil {
					// The sources that did not sync are often why the run failed.
					if printErr := emit(cmd, format, view, view.print); printErr != nil {
						return errors.Join(err, printErr)
					}
					return fmt.Errorf("operation %s: %w", op, err)
				}
			}
			return emit(cmd, format, view, view.print)
		},
	}
	cmd.Flags().StringVar(&sha, "sha", "", "Git SHA the request was made for, recorded with it")
	cmd.Flags().BoolVar(&bootstrap, "bootstrap", false, "queue the first release of a held workspace")
	formatFlag(cmd, &format)
	cmd.Flags().BoolVar(&run, "run", false, "run the queued validation here instead of waiting for factory-worker (local mode)")
	return cmd
}

// indexView is what index reports. Run is set only with --run.
type indexView struct {
	OperationID string    `json:"operation_id"`
	Run         *indexRun `json:"run,omitempty"`
}

type indexRun struct {
	SourceProblems []sourceProblem `json:"source_problems"`
	// Validated is true when a candidate passed the gate and waits for the hold
	// to be resumed.
	Validated    bool                   `json:"validated"`
	Withheld     []publication.Withheld `json:"withheld"`
	Mode         string                 `json:"mode"`
	Generation   int64                  `json:"generation"`
	PublishedSHA string                 `json:"published_sha"`
}

type sourceProblem struct {
	SourceID string `json:"source_id"`
	Outcome  string `json:"outcome"`
	Code     string `json:"code"`
}

func (v indexView) print(out io.Writer) error {
	fmt.Fprintf(out, "pending %s\n", v.OperationID)
	if v.Run == nil {
		return nil
	}
	for _, p := range v.Run.SourceProblems {
		fmt.Fprintf(out, "source %s %s: %s\n", printable(p.SourceID), p.Outcome, printable(p.Code))
	}
	if v.Run.Validated {
		fmt.Fprintln(out, "validated; the workspace is held. Publish with kfactory publication resume, then kfactory index --run")
	}
	for _, w := range v.Run.Withheld {
		fmt.Fprintf(out, "left out %q: %s\n", w.Path, w.Reason)
	}
	if v.Run.Mode == "" { // the run failed before it could read the state
		return nil
	}
	published := v.Run.PublishedSHA
	if published == "" {
		published = "nothing yet"
	}
	_, err := fmt.Fprintf(out, "mode %s, generation %d, published %s\n", v.Run.Mode, v.Run.Generation, published)
	return err
}

// runIndex stores the current version of every configured source, which the
// release gate reads, then runs queued publication operations in this process
// until none is left. It is what factory-worker does on a schedule, for local
// mode, which runs no worker (ADR 0027). The release gate and the hold apply
// unchanged: a held workspace stops at a validated candidate, and the operator
// resumes it.
//
// The sync ignores the poll interval, because a source pinned again a minute
// ago is what the next run is about. A source that cannot be read is named and
// does not stop the run: the gate decides on what is stored. When a later step
// fails, the result so far is returned with the error.
func runIndex(ctx context.Context, syncer *sources.Syncer, releases *publication.Service) (*indexRun, error) {
	results, err := syncer.SyncAll(ctx, "operator", true)
	if err != nil {
		return nil, friendlySources(err)
	}
	run := &indexRun{SourceProblems: []sourceProblem{}, Withheld: []publication.Withheld{}}
	for _, r := range results {
		if r.Outcome != sources.OutcomeComplete {
			run.SourceProblems = append(run.SourceProblems, sourceProblem{r.SourceID, string(r.Outcome), r.Code})
		}
	}
	for range 20 {
		did, err := releases.Process(ctx)
		if errors.Is(err, publication.ErrHeld) {
			run.Validated = true
			continue
		}
		if err != nil {
			return run, err
		}
		if !did {
			break
		}
	}
	st, err := releases.Status(ctx)
	if err != nil {
		return run, err
	}
	run.Withheld = append(run.Withheld, st.Withheld...)
	run.Mode, run.Generation, run.PublishedSHA = st.Mode, st.Generation, st.ActiveSHA
	return run, nil
}

// openIndex opens the workspace's index, with the application role when it is
// configured and the installer role otherwise.
func openIndex(ctx context.Context, cfg config.Config, id string) (*index.Service, error) {
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return nil, err
	}
	dsn := cfg.DatabaseURL
	if dsn == "" {
		dsn = cfg.InstallerDatabaseURL
	}
	if dsn == "" {
		return nil, errNoDatabase
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	svc, _, err := runtime.NewIndex(cfg, db, os.Getenv)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("search configuration: %w", err)
	}
	return svc, nil
}
