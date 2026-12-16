// Package procedure mines reusable procedures from successful executions
// (procedure mining). It is the second half of the learning loop: learning discovery learns from
// failure, this learns from runs that passed an independent objective check.
//
// A procedure candidate is a hypothesis that an ordered pattern of allowed tool
// calls repeatedly led to a verified result for one task and scope. It is never
// evidence and never approved knowledge. Eligibility needs several distinct
// runs inside a window, each with its own independent proof, and no unresolved
// counterexample. A model's claim of success is not proof, and neither is the
// check reference a client reports: the service stores that reference and does
// not verify it. Support counts and a lower bound describe correlation. They
// never claim that the pattern caused the result.
//
// The package has four parts:
//
//   - reduce.go, signature.go, policy.go and detector.go are pure. They turn one
//     run into an Observation of abstract action shapes (tool name, purpose and
//     parameter-schema identifiers, dependency, result category) and a stable
//     signature. Raw arguments, results and text never enter them.
//   - hook.go and store.go plug into the shared learning discovery scanner through
//     discovery.Hook, so candidates, checkpoint, window, quota and the gap outbox
//     are the shared ones. There is no second candidate pipeline.
//   - overlap.go, synth.go and skillcheck.go build a minimal skill proposal from
//     authoritative sources through the agentic curator validators. Skill text is
//     untrusted data. Nothing is executed and no script is generated.
//   - receipts.go derives what happened to a proposal from gap, proposal and
//     merge state.
package procedure
