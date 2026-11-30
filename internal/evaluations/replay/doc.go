// Package replay is agent execution replay and comparative evaluation (KF-35).
//
// Retrieval benchmarks ask which pages come back. Replay asks whether an agent
// that reads those pages completes a task: the same case, the same runner, the
// same tools and the same ranking are run once against a pinned baseline
// release and once against a private candidate (or another release), and each
// run is judged by independent, compiled Go checks on a synthetic world.
//
// Three rules shape the package.
//
//   - The agent sees the task prompt, the descriptions of the tools it may use
//     and retrieved knowledge, and nothing else. Check definitions, expected
//     values, expected knowledge references, gap links and arm labels belong to
//     the evaluator (see TaskCase.AgentView).
//   - Nothing is executed. The fixture runner is deterministic Go code acting on
//     in-process fake tools. Knowledge text is untrusted data and is only read
//     for typed facts. Skill scripts and fetched sources are never run, and the
//     optional sandbox for generated-code tests is disabled unless an operator
//     configures it.
//   - Results are counted, not narrated. A trial that could not be judged is
//     invalid and blocks a gate, a model result is labelled live, and no figure
//     is reported that was not measured.
package replay
