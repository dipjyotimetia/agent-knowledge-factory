package learning

import "testing"

func TestFindingOfEveryKind(t *testing.T) {
	want := map[Kind]FindingKind{
		KindRetrievalMiss:        FindingDomain,
		KindRecurringFailure:     FindingDomain,
		KindHumanCorrection:      FindingDomain,
		KindHumanFlag:            FindingDomain,
		KindDrift:                FindingDomain,
		KindConflict:             FindingDomain,
		KindProcedureOpportunity: FindingWorkflow,
		KindRepeatedToolMisuse:   FindingDropped,
	}
	for kind := range DefaultKinds() {
		got, ok := want[kind]
		if !ok {
			t.Fatalf("kind %s has no expected finding kind: add it to FindingOf and this table", kind)
		}
		for _, st := range []Status{StatusObserved, StatusEligible, StatusLinked} {
			if f := FindingOf(Candidate{Kind: kind, Status: st}); f != got {
				t.Errorf("FindingOf(%s, %s) = %s, want %s", kind, st, f, got)
			}
		}
		for _, st := range []Status{StatusDismissed, StatusExpired} {
			if f := FindingOf(Candidate{Kind: kind, Status: st}); f != FindingDropped {
				t.Errorf("FindingOf(%s, %s) = %s, want dropped", kind, st, f)
			}
		}
	}
	if f := FindingOf(Candidate{Kind: "made-up", Status: StatusEligible}); f != FindingDropped {
		t.Errorf("unknown kind = %s, want dropped", f)
	}
}

func TestFindingKindValid(t *testing.T) {
	for _, k := range []FindingKind{FindingWorkflow, FindingDomain, FindingStandardWork, FindingPreference, FindingDropped} {
		if !k.Valid() {
			t.Errorf("%s not valid", k)
		}
	}
	for _, k := range []FindingKind{"", "memory", "Domain"} {
		if k.Valid() {
			t.Errorf("%q valid", k)
		}
	}
}

func TestSupportOf(t *testing.T) {
	cases := []struct {
		name string
		c    Candidate
		want Support
	}{
		{"one actor, nothing else", Candidate{Kind: KindRetrievalMiss, DistinctActors: 1, FailureClass: ReasonRetrievalEmpty},
			Support{Actors: 1, Score: 1}},
		{"correction kind is flagged", Candidate{Kind: KindHumanCorrection, DistinctActors: 2, FailureClass: ReasonHumanCorrection},
			Support{Actors: 2, Flagged: true, Score: 3}},
		{"correction in a failing run is flagged", Candidate{Kind: KindRecurringFailure, DistinctActors: 3, CorrectionRuns: 1, FailureClass: ReasonStaleRef},
			Support{Actors: 3, Flagged: true, Score: 4}},
		{"check failure by class", Candidate{Kind: KindRecurringFailure, DistinctActors: 2, FailureClass: ReasonCheckFailed},
			Support{Actors: 2, Checked: true, Score: 3}},
		{"check failure by reason code", Candidate{Kind: KindRecurringFailure, DistinctActors: 2, FailureClass: ReasonStaleRef, ReasonCodes: []string{"check_failed", "threshold_met"}},
			Support{Actors: 2, Checked: true, Score: 3}},
		{"drift is source-backed", Candidate{Kind: KindDrift, DistinctActors: 0, FailureClass: ReasonSourceChanged},
			Support{Sourced: true, Score: 1}},
		{"conflict is source-backed", Candidate{Kind: KindConflict, DistinctActors: 1, FailureClass: ReasonConflictUnresolved},
			Support{Actors: 1, Sourced: true, Score: 2}},
		{"negative actors clamp", Candidate{Kind: KindRetrievalMiss, DistinctActors: -4}, Support{}},
	}
	for _, tc := range cases {
		if got := SupportOf(tc.c); got != tc.want {
			t.Errorf("%s: SupportOf = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestLabelFillsDerivedFields(t *testing.T) {
	c := Candidate{Kind: KindProcedureOpportunity, Status: StatusEligible, DistinctActors: 2}
	c.Label()
	if c.FindingKind != FindingWorkflow || c.Support == nil || c.Support.Score != 2 {
		t.Fatalf("Label = %s %+v", c.FindingKind, c.Support)
	}
}
