// Package dataaccess defines, parses and validates structured data-access
// contracts (KF-32).
//
// A contract tells an agent how to obtain current data from a system of
// record: which logical tool, which read-only operation, which permission
// policy and which parameter shape. It never stores rows, never carries a
// credential, and never grants access. The agent runtime must hold its own
// permission. Everything in this package is pure metadata work. Nothing here
// opens a connection, runs a query, calls a tool or fetches a URL.
//
// Mapping to OKF v0.3. A contract is an ordinary OKF concept of type
// DataAccess whose frontmatter has one extension key, data_access. The okf
// package keeps unknown keys as Concept.Extensions, so the document stays
// conformant and no companion file is needed. The title, description,
// status, sources and trust events keep their OKF meaning. The contract's
// "sources" list names the ids of the concept's own OKF sources entries.
// A DataAccess page without the key is a legacy advisory page: it is served
// as before and is never presented as a validated structured contract.
package dataaccess
