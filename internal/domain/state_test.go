package domain

import "testing"

func TestCanTransition(t *testing.T) {
	if !CanTransition(StateNew, StateTriaged) {
		t.Fatal("new to triaged")
	}
	if CanTransition(StateNew, StatePublished) {
		t.Fatal("new must not jump to published")
	}
	if CanTransition(StateVerified, StateNew) {
		t.Fatal("verified is terminal")
	}
	if !CanTransition(StateInsufficientEvidence, StateTriaged) {
		t.Fatal("a transient abstention must be able to reopen the gap")
	}
	if CanTransition(StateInsufficientEvidence, StateInvestigating) || CanTransition(StateInsufficientEvidence, StateProposalReady) {
		t.Fatal("insufficient evidence may only reopen through triage")
	}
	if CanTransition(StateNew, StateNew) {
		t.Fatal("same state is not a transition")
	}
}
