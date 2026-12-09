package publish

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// These two queries are the only GitHub mutations that can change whether a
// pull request merges. The allowlist compares the query with whitespace
// removed, and it refuses every other GraphQL document, including
// mergePullRequest and a direct REST merge. Enabling pins the head that the
// gates checked: GitHub refuses the mutation if the head has moved since.
const (
	enableAutoMergeQuery  = `mutation EnableNonSkillAutoMerge($pullRequestId:ID!,$expectedHeadOid:GitObjectID!){enablePullRequestAutoMerge(input:{pullRequestId:$pullRequestId,expectedHeadOid:$expectedHeadOid,mergeMethod:SQUASH}){clientMutationId}}`
	disableAutoMergeQuery = `mutation DisableNonSkillAutoMerge($pullRequestId:ID!){disablePullRequestAutoMerge(input:{pullRequestId:$pullRequestId}){clientMutationId}}`
)

var (
	nodeIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_]{4,80}$`)
	headOIDPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// graphBody is the only body allowed on POST /graphql.
type graphBody struct {
	Query     string            `json:"query"`
	Variables map[string]string `json:"variables"`
}

func allowAutoMergeGraphQL(body any) error {
	g, ok := body.(graphBody)
	if !ok {
		return errors.New("refusing graphql call")
	}
	q := stripSpace(g.Query)
	vars := 1
	switch q {
	case stripSpace(enableAutoMergeQuery):
		vars = 2
		if !headOIDPattern.MatchString(g.Variables["expectedHeadOid"]) {
			return errors.New("refusing graphql head")
		}
	case stripSpace(disableAutoMergeQuery):
	default:
		return errors.New("refusing graphql query")
	}
	if len(g.Variables) != vars || !nodeIDPattern.MatchString(g.Variables["pullRequestId"]) {
		return errors.New("refusing graphql target")
	}
	return nil
}

func stripSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
			return -1
		}
		return r
	}, s)
}

// AutoMergePolicy is the workspace opt-in. Enabled defaults to false. Killed
// is the process kill switch and cannot be set from the config file. The file
// and byte caps are hard-clamped.
type AutoMergePolicy struct {
	Enabled  bool
	Killed   bool
	MaxFiles int
	MaxBytes int
}

func (p AutoMergePolicy) fileCap() int {
	switch {
	case p.MaxFiles <= 0:
		return 5
	case p.MaxFiles > 20:
		return 20
	default:
		return p.MaxFiles
	}
}

func (p AutoMergePolicy) byteCap() int {
	switch {
	case p.MaxBytes <= 0:
		return 16 << 10
	case p.MaxBytes > 64<<10:
		return 64 << 10
	default:
		return p.MaxBytes
	}
}

// AutoMergeRequest is what the curator asks the narrow merge path to consider.
// The forge re-reads the pull request. Caller-supplied paths are not trusted.
type AutoMergeRequest struct {
	Policy         AutoMergePolicy
	Number         int
	HeadSHA        string
	Decision       string
	EvalPassed     bool
	EvidencePinned bool
	Contradictions int
	// Risk is the proposal's risk level. Only "low" may auto-merge.
	Risk string
	// NeedsConfirmation is true when any sentence of the proposal is listed
	// for reviewer acknowledgement, so it is not machine-verified.
	NeedsConfirmation bool
	// Blocked reports whether a changed path is a withdrawn knowledge item or
	// a quarantined path. It must be set: the forge refuses without it.
	Blocked func(path string) bool
	// NoArm re-checks a pull request without ever arming it (a parked
	// review). A pull request that is not armed is refused as parked; one
	// that is armed still runs every gate and is disarmed if one fails or
	// its head has moved.
	NoArm bool
}

// AutoMergeResult is an audit record. It holds counts and a reason code, never
// file text. Action is enabled, disabled or refused.
type AutoMergeResult struct {
	Action string
	Reason string
	Number int
	Files  int
	Bytes  int
	Head   string
}

// RequestNonSkillAutoMerge is the only method that enables or disables GitHub
// auto-merge. It refuses skills, scripts, a killed switch, a failed gate and
// any ruleset the App can bypass. The Publisher interface does not include it.
func (g *GitHub) RequestNonSkillAutoMerge(ctx context.Context, req AutoMergeRequest) (AutoMergeResult, error) {
	out := AutoMergeResult{Number: req.Number, Action: "refused", Reason: "disabled"}
	if req.Number <= 0 {
		out.Reason = "pull-request"
		return out, nil
	}
	pr, err := g.pullNode(ctx, req.Number)
	if err != nil {
		return out, err
	}
	out.Head = pr.Head
	// The kill switch and the opt-out both disarm a pull request that already
	// has auto-merge enabled: turning the opt-in off must not leave it armed.
	if req.Policy.Killed || !req.Policy.Enabled {
		if req.Policy.Killed {
			out.Reason = "kill-switch"
		}
		if pr.AutoMerge {
			if err := g.graph(ctx, disableAutoMergeQuery, map[string]string{"pullRequestId": pr.NodeID}); err != nil {
				return out, err
			}
			out.Action = "disabled"
		}
		return out, nil
	}
	if req.NoArm && !pr.AutoMerge {
		out.Reason = "parked"
		return out, nil
	}
	// Every gate below is evaluated at the head the caller reviewed, and the
	// mutation pins it. Without a head there is nothing to pin.
	// A pull request armed earlier is disarmed when the head it was evaluated
	// at is unknown or has moved: GitHub checks expectedHeadOid only when
	// auto-merge is enabled, and keeps it armed after a later push.
	if req.HeadSHA == "" || pr.Head != req.HeadSHA {
		out.Reason = "stale-head"
		if req.HeadSHA == "" {
			out.Reason = "head-unpinned"
		}
		if pr.AutoMerge {
			if err := g.graph(ctx, disableAutoMergeQuery, map[string]string{"pullRequestId": pr.NodeID}); err != nil {
				return out, err
			}
			out.Action = "disabled"
		}
		return out, nil
	}
	// From here on every refusal also disarms a pull request that is already
	// armed: a gate that now fails (a new eval, a withdrawal, a ruleset the
	// App can bypass, a failed check) must not leave GitHub to merge it later.
	refuse := func(reason string) (AutoMergeResult, error) {
		out.Reason = reason
		if pr.AutoMerge {
			if err := g.graph(ctx, disableAutoMergeQuery, map[string]string{"pullRequestId": pr.NodeID}); err != nil {
				return out, err
			}
			out.Action = "disabled"
		}
		return out, nil
	}
	files, nbytes, err := g.pullFiles(ctx, req.Number, pr.Head, req.Policy)
	if errors.Is(err, errPullDeletion) {
		return refuse("deletion")
	}
	if errors.Is(err, errPullPath) {
		return refuse("path")
	}
	if err != nil {
		return out, err
	}
	out.Files, out.Bytes = len(files), nbytes
	reason, ok := admit(req, files, nbytes)
	if !ok {
		return refuse(reason)
	}
	if err := g.VerifyPublicationRules(ctx, RulesPolicy{AutoMergeNonSkill: true}); err != nil {
		return refuse("ruleset")
	}
	runs, total, err := g.checkRuns(ctx, pr.Head)
	if err != nil {
		return out, err
	}
	if reason, ok = checksAllow(total, runs); !ok {
		return refuse(reason)
	}
	if pr.AutoMerge {
		out.Action, out.Reason = "enabled", "already"
		return out, nil
	}
	if err := g.graph(ctx, enableAutoMergeQuery, map[string]string{"pullRequestId": pr.NodeID, "expectedHeadOid": pr.Head}); err != nil {
		return out, err
	}
	out.Action, out.Reason = "enabled", "gates-passed"
	return out, nil
}

func admit(req AutoMergeRequest, files map[string]string, nbytes int) (string, bool) {
	if req.Decision != curator.DecisionUpdate && req.Decision != curator.DecisionRetire {
		return "decision", false
	}
	prop := curator.Proposal{Decision: req.Decision}
	for itemPath, body := range files {
		prop.Edits = append(prop.Edits, curator.Edit{Path: itemPath, New: body})
		if strings.Contains(itemPath, "..") || strings.HasPrefix(itemPath, "/") {
			return "path", false
		}
		if len(policy.ScanSecrets("file", body)) > 0 {
			return "secret", false
		}
	}
	if curator.SignOffRequired(prop) {
		return "skill-signoff", false
	}
	if req.Blocked == nil {
		return "withdrawal-unchecked", false
	}
	for itemPath := range files {
		if req.Blocked(itemPath) {
			return "withdrawn-or-quarantined", false
		}
	}
	if req.Risk != "low" {
		return "risk", false
	}
	if req.NeedsConfirmation {
		return "acknowledge", false
	}
	if len(files) == 0 || len(files) > req.Policy.fileCap() || nbytes > req.Policy.byteCap() {
		return "blast-radius", false
	}
	if !req.EvalPassed {
		return "eval", false
	}
	if !req.EvidencePinned {
		return "evidence", false
	}
	if req.Contradictions > 0 {
		return "contradiction", false
	}
	return "", true
}

func checksAllow(total int, runs []checkRun) (string, bool) {
	if total <= 0 || len(runs) == 0 {
		return "checks-missing", false
	}
	if total != len(runs) || total > 100 {
		return "checks-incomplete", false
	}
	for _, run := range runs {
		if run.Status != "completed" {
			return "checks-pending", false
		}
		if run.Conclusion != "success" {
			return "checks-failed", false
		}
	}
	return "", true
}

type checkRun struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type pullNode struct {
	NodeID    string
	Head      string
	AutoMerge bool
}

func (g *GitHub) pullNode(ctx context.Context, number int) (pullNode, error) {
	raw, status, header, err := g.requestFull(ctx, http.MethodGet, g.repoPath(fmt.Sprintf("/pulls/%d", number)), nil)
	if err != nil {
		return pullNode{}, err
	}
	if status != http.StatusOK {
		return pullNode{}, g.statusError(http.MethodGet, status, header, raw)
	}
	var body struct {
		NodeID    string `json:"node_id"`
		AutoMerge any    `json:"auto_merge"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return pullNode{}, err
	}
	if !nodeIDPattern.MatchString(body.NodeID) || len(body.Head.SHA) != 40 {
		return pullNode{}, errors.New("pull request identity is not usable")
	}
	return pullNode{NodeID: body.NodeID, Head: body.Head.SHA, AutoMerge: body.AutoMerge != nil}, nil
}

func (g *GitHub) pullFiles(ctx context.Context, number int, head string, policy AutoMergePolicy) (map[string]string, int, error) {
	raw, status, header, err := g.requestFull(ctx, http.MethodGet, g.repoPath(fmt.Sprintf("/pulls/%d/files?per_page=100", number)), nil)
	if err != nil {
		return nil, 0, err
	}
	if status != http.StatusOK {
		return nil, 0, g.statusError(http.MethodGet, status, header, raw)
	}
	var listed []struct {
		Filename string `json:"filename"`
		Previous string `json:"previous_filename"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, 0, err
	}
	if len(listed) == 0 || len(listed) > policy.fileCap() {
		return nil, len(listed), nil
	}
	out := map[string]string{}
	total := 0
	for _, file := range listed {
		// A rename deletes its previous path, so it is a deletion. Any other
		// entry that names a previous path is refused too: only the new path
		// would reach the skill and size gates.
		if file.Status == "removed" || file.Status == "renamed" || file.Previous != "" {
			return nil, 0, errPullDeletion
		}
		if file.Filename == "" || strings.Contains(file.Filename, "..") || strings.HasPrefix(file.Filename, "/") {
			return nil, 0, errPullPath
		}
		body, err := g.blobAt(ctx, file.Filename, head)
		if err != nil {
			return nil, 0, err
		}
		out[file.Filename] = body
		total += len(body)
		if total > policy.byteCap() {
			return out, total, nil
		}
	}
	return out, total, nil
}

func (g *GitHub) blobAt(ctx context.Context, itemPath, ref string) (string, error) {
	raw, status, header, err := g.requestFull(ctx, http.MethodGet, g.repoPath("/contents/"+escapeRepoPath(itemPath)+"?ref="+url.QueryEscape(ref)), nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", g.statusError(http.MethodGet, status, header, raw)
	}
	var body struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", err
	}
	if body.Encoding != "base64" {
		return "", errors.New("content encoding")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body.Content, "\n", ""))
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func (g *GitHub) checkRuns(ctx context.Context, sha string) ([]checkRun, int, error) {
	raw, status, header, err := g.requestFull(ctx, http.MethodGet, g.repoPath("/commits/"+sha+"/check-runs?per_page=100"), nil)
	if err != nil {
		return nil, 0, err
	}
	if status != http.StatusOK {
		return nil, 0, g.statusError(http.MethodGet, status, header, raw)
	}
	var body struct {
		Total int        `json:"total_count"`
		Runs  []checkRun `json:"check_runs"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, 0, err
	}
	return body.Runs, body.Total, nil
}

var (
	errPullDeletion = errors.New("pull request deletes a file")
	errPullPath     = errors.New("pull request path is not relative")
)

func escapeRepoPath(itemPath string) string {
	parts := strings.Split(itemPath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func (g *GitHub) graph(ctx context.Context, query string, vars map[string]string) error {
	raw, status, header, err := g.requestFull(ctx, http.MethodPost, "/graphql", graphBody{Query: query, Variables: vars})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return g.statusError(http.MethodPost, status, header, raw)
	}
	var body struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	if len(body.Errors) > 0 {
		return errors.New("graphql refused the auto-merge change")
	}
	return nil
}
