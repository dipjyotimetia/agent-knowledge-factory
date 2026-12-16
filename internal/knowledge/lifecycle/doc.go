// Package lifecycle is the pure part of knowledge lifecycle: the lifecycle metadata of a
// knowledge item, the workspace's lifecycle and authority policy, the checks a
// new item must pass and the serving window computed when a release is indexed.
//
// It performs no I/O and reads no clock of its own. Authority is never read from
// a document. A document can state its owner, scope, validity and review dates
// as namespaced x-akf-* fields. Those are claims by the author. Rank comes only
// from the Policy, which the operator configures, together with the sources the
// registry says an item cites. Metadata that is absent marks an item as legacy
// and incomplete: it is still served, and it is granted no authority.
package lifecycle
