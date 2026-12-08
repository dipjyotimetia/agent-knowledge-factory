package domain

import (
	"errors"
	"strings"
	"testing"
)

func validReport() GapReport {
	return GapReport{WorkspaceID: "ws", AgentRunID: "run", TaskKind: "task", Category: CategoryMissingProcedure,
		Summary: "s", Observed: "o", Expected: "e", ClientEventID: "c"}
}

// A rejected report names the field and a fixed reason, never the value.
func TestValidateReportNamesFieldAndReason(t *testing.T) {
	secretish := "VALUE-THAT-MUST-NOT-ECHO"
	bad := "trace:" + secretish
	cases := []struct {
		mutate        func(*GapReport)
		field, reason string
	}{
		{func(r *GapReport) { r.Summary = "" }, "summary", ReasonRequired},
		{func(r *GapReport) { r.AgentRunID = "" }, "agent_run_id", ReasonRequired},
		{func(r *GapReport) { r.Summary = strings.Repeat(secretish, 40) }, "summary", ReasonTooLong},
		{func(r *GapReport) { r.Category = "" }, "category", ReasonRequired},
		{func(r *GapReport) { r.Category = secretish }, "category", ReasonInvalidValue},
		{func(r *GapReport) { r.Severity = secretish }, "severity", ReasonInvalidValue},
		{func(r *GapReport) { r.KnowledgeRefs = make([]string, 21) }, "knowledge_refs", ReasonTooMany},
		{func(r *GapReport) { r.TraceRef = &bad }, "trace_ref", ReasonInvalidValue},
		{func(r *GapReport) { r.WorkspaceID = "" }, "workspace_id", ReasonInvalidValue},
	}
	for _, c := range cases {
		r := validReport()
		c.mutate(&r)
		err := ValidateReport(r)
		var re *ReportError
		if !errors.As(err, &re) || re.Field != c.field || re.Reason != c.reason {
			t.Fatalf("want %s %s, got %v", c.field, c.reason, err)
		}
		if strings.Contains(err.Error(), secretish) {
			t.Fatalf("error echoes the value: %v", err)
		}
	}
	r := validReport()
	r.TraceRef = &bad
	if !errors.Is(ValidateReport(r), ErrInvalidTraceRef) {
		t.Fatal("trace_ref failure no longer matches ErrInvalidTraceRef")
	}
	for _, sev := range append(GapSeverities(), "") {
		r := validReport()
		r.Severity = sev
		if err := ValidateReport(r); err != nil {
			t.Fatalf("severity %q: %v", sev, err)
		}
	}
}
