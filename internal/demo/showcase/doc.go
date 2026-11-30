// Package showcase is the data side of the V2 banking showcase (KF-38): the
// scenario manifest, the run report and the safety guard.
//
// It holds no scenario logic and no merge capability. The scenarios live in the
// test files of internal/demo, which drive the public flows against a real
// PostgreSQL database and the in-memory fixture forge. A human merge is
// simulated only there, through the fixture forge's test-only HumanMerge.
//
// Everything here is synthetic. A report built from it says so and never
// claims a live model result.
package showcase
