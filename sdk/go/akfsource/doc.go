// Package akfsource is the read-only contract a source connector implements.
//
// A connector discovers changes inside an allowlisted scope, fetches one
// immutable version of one object, and reports who may see it. It never
// writes to the source, never executes what it fetches, and never follows a
// URL it was not configured with. The factory keeps the sync cursor and
// advances it only after the page's effects commit. See [Checkpoint].
//
// Credentials are references. [ParseSecretRef] accepts env:NAME and
// oauth:NAME. The name is a lookup key. The secret value is not part of the
// reference, is not stored, and must not be logged.
//
// [Allowlist] is the host and path scope the shared transport enforces.
// [NormalizeTags] turns provider principals into workspace-relative tags.
// Empty tags do not hide an object. A caller that presents tags sees a tagged
// object only when the sets overlap. A tagged object is hidden from a caller
// who presents no tags, in every ACL mode. A source that enforces ACLs
// (mapped) stores an object with no usable principal as [TagACLUnknown], so
// no caller sees it.
//
// [EvidencePin] is the identity a snapshot must carry before it is stored:
// source, location, version (or etag) and content digest.
package akfsource
