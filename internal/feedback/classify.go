package feedback

import (
	"regexp"
	"strings"
	"time"
)

// The deterministic rules. They look at whole words in the sanitised text and
// decide conservatively: anything that is not clearly a durable correction is
// either local (preference, task, temporary) or unknown. A correction cue is
// required before any text can be a durable kind.
var (
	preferenceRE = regexp.MustCompile(`(?i)\b(?:i|we)\s+(?:really\s+|usually\s+|always\s+)?(?:prefer|like|want|would rather|would like)\b|\bmy\s+(?:preference|preferred|style|favou?rite|setup|workflow)\b|\bplease\s+(?:always|never|stop|keep)\b|\bcall me\b|\bin my (?:style|format)\b|\bi'?d (?:rather|prefer)\b`)
	taskRE       = regexp.MustCompile(`(?i)\b(?:this|the current|today'?s)\s+(?:task|run|session|conversation|ticket|request|case|customer)\b|\bjust (?:this|for this)\s+(?:time|once|case)\b|\bonly (?:for|in) this\b|\bfor this (?:one|case|customer|ticket)\b`)
	temporaryRE  = regexp.MustCompile(`(?i)\btemporar(?:y|ily)\b|\bwork-?around\b|\bfor now\b|\buntil (?:the )?(?:next|end|monday|tuesday|wednesday|thursday|friday|saturday|sunday|tomorrow)\b|\bthis (?:week|month|sprint|quarter)\b|\bone-?off\b|\bexception (?:for|to)\b|\bwaive[dr]?\b`)
	cueRE        = regexp.MustCompile(`(?i)\b(?:is|are|was|were)\s+(?:now\s+)?(?:wrong|incorrect|outdated|stale|inaccurate|obsolete|deprecated|misleading|missing)\b|\b(?:should|must|needs? to)\s+(?:be|use|read|say|include|call|require|come)\b|\binstead of\b|\bno longer\b|\bactually\b|\brenamed\b|\bchanged to\b`)
	dataRE       = regexp.MustCompile(`(?i)\b(?:table|column|schema|endpoint|query|field|payload|header|api|database|index|partition|datasource|dataset|topic|queue|permission|grant|read-only)\b`)
	procedureRE  = regexp.MustCompile(`(?i)\b(?:step|steps|procedure|runbook|process|workflow|checklist|approval|sign-?off|escalat\w*|before|after|first|order)\b`)
)

// Input is what the deterministic classifier may look at. It is already
// sanitised and screened.
type Input struct {
	Observation string
	Screen      string
	Channel     Channel
	ActorID     string
	RunID       string
	WorkspaceID string
	// Subject is the proposal or PR identifier of a review-diff observation.
	Subject string
	Hints   Hints
	Now     time.Time
}

// Result is the classification a rule or a model decided. Authority is not part
// of it: it is always unverified until a reviewer or the evidence validator
// acts.
type Result struct {
	Kind       Kind
	Scope      Scope
	ScopeID    string
	ValidFrom  time.Time
	ValidUntil *time.Time
	Status     Status
	Reason     string
}

// Classify applies the deterministic rules and then the hints. A hint can make
// the result narrower or shorter-lived and can never widen scope, raise
// authority or turn unknown text into a durable correction. Uncertainty is
// unknown with status new, which is queued for a person, never discarded.
func Classify(in Input) Result {
	now := in.Now.UTC()
	res := Result{Kind: KindUnknown, Scope: ScopeTask, ScopeID: firstNonEmpty(in.RunID, in.Subject, "unknown"), ValidFrom: now, Status: StatusNew}
	if in.Screen != ScreenClean {
		res.Reason = "injection-suspected"
		return res
	}
	if in.Channel == ChannelPRDiff {
		res.Kind, res.Status, res.Reason = KindReviewComment, StatusClassified, "channel:pr-diff"
		res.ScopeID = firstNonEmpty(in.Subject, "unknown")
		return res
	}
	text := in.Observation
	actorScope := func() { res.Scope, res.ScopeID = ScopeActor, firstNonEmpty(in.ActorID, "unknown") }
	switch {
	case taskRE.MatchString(text):
		res.Kind, res.Status, res.Reason = KindTaskContext, StatusClassified, "marker:task"
	case preferenceRE.MatchString(text):
		res.Kind, res.Status, res.Reason = KindUserPreference, StatusClassified, "marker:preference"
		actorScope()
	case temporaryRE.MatchString(text):
		res.Kind, res.Reason = KindTemporaryException, "marker:temporary"
		actorScope()
	case cueRE.MatchString(text) && len(strings.Fields(text)) >= 3:
		res.Status = StatusClassified
		res.Scope, res.ScopeID = ScopeWorkspace, in.WorkspaceID
		switch {
		case dataRE.MatchString(text):
			res.Kind, res.Reason = KindDataAccessCorrection, "cue:data-access"
		case procedureRE.MatchString(text):
			res.Kind, res.Reason = KindProcedureCorrection, "cue:procedure"
		default:
			res.Kind, res.Reason = KindDomainCorrection, "cue:domain"
		}
	default:
		res.Reason = "no-cue"
	}
	applyHints(&res, in, actorScope)
	if res.Kind == KindTemporaryException {
		if res.ValidUntil == nil {
			// Without an expiry the exception cannot be used and cannot become
			// permanent. It waits for a person who names an expiry and an owner.
			res.Status = StatusNew
			res.Reason += "+expiry-required"
		} else {
			res.Status = StatusClassified
		}
	}
	return res
}

func applyHints(res *Result, in Input, actorScope func()) {
	h := in.Hints
	if h.ValidUntil != "" {
		until, err := time.Parse(time.RFC3339, h.ValidUntil)
		switch {
		case err != nil || until.After(in.Now.Add(MaxHintExpiry)):
			res.Reason += "+hint-expiry-ignored"
		case !until.After(in.Now):
			res.Status = StatusExpired
			u := in.Now.Add(time.Microsecond)
			res.ValidUntil = &u
			res.ValidFrom = in.Now
			res.Reason += "+hint-expired"
			return
		default:
			u := until.UTC()
			res.ValidUntil = &u
			if res.Kind.Durable() {
				// An expiry hint means the statement is not a lasting rule.
				res.Kind, res.Reason = KindTemporaryException, res.Reason+"+hint-expiry"
				if res.Scope == ScopeWorkspace {
					actorScope()
				}
			}
		}
	}
	switch Scope(h.Scope) {
	case ScopeTask:
		if res.Scope != ScopeTask {
			res.Scope, res.ScopeID = ScopeTask, firstNonEmpty(in.RunID, in.Subject, "unknown")
			res.Reason += "+hint-task-only"
			if res.Kind.Durable() {
				res.Kind = KindTaskContext
			}
		}
	case ScopeActor:
		if res.Scope == ScopeWorkspace || res.Scope == ScopeTeam {
			actorScope()
			res.Reason += "+hint-actor"
		}
	case ScopeTeam:
		if res.Scope == ScopeWorkspace && teamPattern.MatchString(h.ScopeID) {
			res.Scope, res.ScopeID = ScopeTeam, h.ScopeID
			res.Reason += "+hint-team"
		}
	}
	switch k := Kind(h.Kind); k {
	case KindUserPreference, KindTaskContext, KindTemporaryException, KindReviewComment:
		if res.Kind.Durable() || res.Kind == KindUnknown {
			res.Kind = k
			res.Reason += "+hint-kind"
			if res.Status == StatusNew && k != KindTemporaryException {
				res.Status = StatusClassified
			}
			switch k {
			case KindUserPreference, KindTemporaryException:
				actorScope()
			default:
				res.Scope, res.ScopeID = ScopeTask, firstNonEmpty(in.RunID, in.Subject, "unknown")
			}
		}
	case "":
	default:
		if k.Valid() && k != res.Kind {
			// A hint can never claim a durable kind the text does not support.
			res.Reason += "+hint-ignored"
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
