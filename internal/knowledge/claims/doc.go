// Package claims extracts typed claims from knowledge items and decides, by an
// explicit and explainable rule, whether two of them conflict (knowledge lifecycle). It is
// pure: it reads no database and no clock.
//
// A claim names an entity, a predicate and a scope. Identity is never a regex
// token alone, so the same status word in two unrelated services is not a
// contradiction, and neither are two different values that hold in different
// scopes or at different times. Authority rank is assigned here from the
// operator's policy and the item's registered sources, never from the item and
// never by a model. A conflict with a clear configured precedence yields a
// correction candidate for the lower-ranked claim's item. Anything else,
// including equal rank, unknown rank, unknown scope and unknown time, is
// escalated to the owner. No path in this package resolves a conflict by
// recency, wording or a model's judgment.
package claims
