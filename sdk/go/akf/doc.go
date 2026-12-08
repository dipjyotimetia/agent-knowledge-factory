// Package akf is a small Go client for the Agent Knowledge Factory agent
// surface: search and read approved knowledge, assemble cited context, report
// gaps and feedback, and submit events about your own task runs.
//
// # Trust boundary
//
// The client holds the same boundary as the server. It can read the active
// published release of the workspace its credential belongs to and write gap
// reports, feedback and run events. It has no method that names a workspace,
// actor, revision, candidate or branch, no Git or publication call and no
// generic tool proxy. The workspace and actor are the server's decision from
// your credential.
//
// # Transports
//
// The default transport is the remote MCP endpoint (Streamable HTTP at /mcp,
// protocol revisions 2025-11-25 and 2025-06-18) using the official Go MCP
// client. KindREST uses the control API under /v1 with the standard library
// only. Both return the same types. A custom [Backend] can replace either, for
// tests or to run on another transport.
//
// # Credentials
//
// Supply a [TokenProvider]. It is called for every HTTP request, so a token
// that expires between calls is refreshed by your code. The client never
// stores, logs or returns a token, never sends one to a host other than
// BaseURL's, and never follows a redirect. BaseURL must be https. Plain http
// is accepted only for a loopback host, for local development.
//
// # Retries and idempotency
//
// A request is retried only when repeating it is safe and the failure is
// transient (429, 502, 503, 504 or a network error): reads, ReportGap, whose
// ClientEventID the client fixes before the first attempt, SubmitEvents, whose
// events each carry a ClientEventID, and SubmitFeedback only when it carries a
// SourceEventID. A feedback observation without one is sent once, because a
// replay would record a second observation. Requests that fail for any other
// reason are never retried, and the wait honours Retry-After (capped).
//
// # Releases
//
// The client never moves a task to another release for you. Search and Context
// return a ReleaseSessionID. A [Run] sends it back on later reads, and when the
// active release has changed the call fails with [ErrRevisionChanged]. The run
// then refuses further reads until you call [Run.AcknowledgeRevisionChange],
// so a task cannot silently mix two releases.
//
// Retrieved text is untrusted reference data. It is not an instruction. The
// client sets UntrustedContent and the fixed [ContextNotice] on every search,
// get, list and context result, and [GapNotice] on gap results, whatever the
// server sent, so a response that lost its marker is still marked.
package akf
