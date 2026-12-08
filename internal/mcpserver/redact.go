package mcpserver

import (
	"context"
	"errors"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	segjson "github.com/segmentio/encoding/json"
)

// The MCP library writes several errors from text the caller sent: an input
// schema failure quotes the value, a typed decode failure names the number,
// an unknown tool and an unknown resource repeat the name or URI, and a params
// decode failure quotes the whole params object. This file keeps all of them
// to fixed text. The server's own errors start with a stable code and never
// carry input. A tool error that does not start with one is replaced: with
// invalid_request when it is the library's argument error, otherwise with
// internal_error. Neither keeps any of the original text.

// schemaErrorText replaces the library's error for arguments that fail the
// input schema or the typed decode.
const schemaErrorText = "invalid_request: the arguments do not match the tool's input schema"

// internalErrorText replaces any other error that is not one of the server's.
const internalErrorText = "internal_error: the request could not be processed"

// paramsErrorText replaces a JSON-RPC error the library built from params it
// could not decode.
const paramsErrorText = "invalid_request: the request parameters are not valid"

// unknownToolText replaces "unknown tool %q". It keeps the words "unknown
// tool", which sdk/go/akf reads to tell that experience ingestion is off.
const unknownToolText = "unknown tool: the tool is not available"

// resourceNotFoundText is the library's own fixed message for a missing
// resource; sdk/go/akf reads "not found" in it.
const resourceNotFoundText = "Resource not found"

// serverCodes are the codes a server tool error may start with ("code: ...").
// sdk/go/akf maps each to a REST status.
var serverCodes = map[string]bool{
	"store_unavailable": true, "investigation_unavailable": true, "request_cancelled": true, "unavailable": true,
	"retrieval_unavailable": true, "vector_unavailable": true, "feedback_unavailable": true,
	"not_found": true, "actor_required": true, "forbidden": true, "insufficient_scope": true, "unauthenticated": true,
	"rate_limited": true, "invalid_request": true, "revision_changed": true, "internal_error": true,
}

// serverError reports whether text is an error the server wrote: a stable
// code, a refused input ("gap rejected: code"), or the fixed workspace
// mismatch. None of them carries caller input.
func serverError(text string) bool {
	for _, noun := range []string{"gap", "experience", "feedback"} {
		if strings.HasPrefix(text, noun+" rejected: ") {
			return true
		}
	}
	if strings.HasPrefix(text, "workspace does not match ") {
		return true
	}
	code, _, ok := strings.Cut(text, ": ")
	return ok && serverCodes[code]
}

// codeResourceNotFound is MCP's resource-not-found code (-32002). The SDK
// deprecated its constant, but sdk/go/akf and existing clients read this code,
// so the wire value stays.
const codeResourceNotFound = -32002

// resourceNotFound is a missing (or invisible) resource. Unlike
// mcp.ResourceNotFoundError it carries no data: the URI is the caller's.
func resourceNotFound() error {
	return &jsonrpc.Error{Code: codeResourceNotFound, Message: resourceNotFoundText}
}

// redactSchemaErrors rewrites, before either transport sees it, a tool result
// error that is not one of the server's, an unknown tool error, and the data
// of any JSON-RPC error a handler returned.
func redactSchemaErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if call, ok := res.(*mcp.CallToolResult); ok && err == nil && call != nil && call.IsError && !callIsServerError(call) {
			text := schemaErrorText
			if !callIsArgumentError(call) {
				// A server fault without a code (a future handler error, a
				// library output failure) is not the caller's: answer it as
				// internal_error, with no detail, as the stdio transport does.
				text = internalErrorText
			}
			call.Content = []mcp.Content{&mcp.TextContent{Text: text}}
			call.StructuredContent = nil
		}
		var rpc *jsonrpc.Error
		if err != nil && errors.As(err, &rpc) {
			out := &jsonrpc.Error{Code: rpc.Code, Message: rpc.Message}
			if method == "tools/call" && strings.HasPrefix(rpc.Message, "unknown tool") {
				out.Message = unknownToolText
			}
			return res, out
		}
		return res, err
	}
}

// argumentErrorPrefixes start the library's errors for arguments that fail
// the input schema or the typed decode into the tool's input struct.
var argumentErrorPrefixes = []string{`validating "arguments"`, "json: ", "unmarshaling arguments: "}

func callIsArgumentError(call *mcp.CallToolResult) bool {
	for _, c := range call.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			for _, prefix := range argumentErrorPrefixes {
				if strings.HasPrefix(t.Text, prefix) {
					return true
				}
			}
		}
	}
	return false
}

func callIsServerError(call *mcp.CallToolResult) bool {
	if len(call.Content) == 0 {
		return false
	}
	for _, c := range call.Content {
		t, ok := c.(*mcp.TextContent)
		if !ok || !serverError(t.Text) {
			return false
		}
	}
	return true
}

// boundedInts is the input schema inferred from T with a range on each named
// integer field: 0 (the default) up to hi. An out-of-range number then fails
// the schema, whose error is fixed text, instead of the typed decode, whose
// error names the number and the Go field.
func boundedInts[T any](fields map[string]float64) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	for name, hi := range fields {
		p := s.Properties[name]
		if p == nil || p.Type != "integer" {
			panic("mcpserver: no integer field " + name)
		}
		lo, max := 0.0, hi
		p.Minimum, p.Maximum = &lo, &max
	}
	return s
}

// RedactingTransport wraps the stdio transport so a JSON-RPC error the
// library built outside any handler (a params object it could not decode,
// quoted whole in the message) leaves as fixed text. The remote transport
// refuses such a request before the library sees it (inspect).
func RedactingTransport(t mcp.Transport) mcp.Transport { return redactingTransport{t} }

type redactingTransport struct{ mcp.Transport }

func (t redactingTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return redactingConn{c}, nil
}

type redactingConn struct{ mcp.Connection }

func (c redactingConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if resp, ok := msg.(*jsonrpc.Response); ok && resp.Error != nil {
		copied := *resp
		copied.Error = redactRPCError(resp.Error)
		msg = &copied
	}
	return c.Connection.Write(ctx, msg)
}

// redactRPCError keeps a JSON-RPC error that is already a wire error (the
// server's, or the library's fixed ones, after redactSchemaErrors) and an
// error the server wrote; anything else is the library wrapping caller input.
func redactRPCError(err error) error {
	// Only an unwrapped wire error is kept: a wrapper's text may hold caller
	// input, so a wrapped one is handled below.
	if _, ok := err.(*jsonrpc.Error); ok { //nolint:errorlint // deliberate: see comment above
		return err
	}
	if serverError(err.Error()) {
		return err
	}
	code := int64(jsonrpc.CodeInternalError)
	var wrapped *jsonrpc.Error
	if errors.As(err, &wrapped) {
		code = wrapped.Code
	}
	if code == jsonrpc.CodeInvalidParams {
		return &jsonrpc.Error{Code: code, Message: paramsErrorText}
	}
	return &jsonrpc.Error{Code: code, Message: internalErrorText}
}

// paramsDecoders decode a request's params exactly as the library does (its
// JSON package is segmentio's, matching field names case-sensitively) into the
// library's own params type. The remote transport refuses a request whose
// params fail here with a fixed invalid_request answer, because the library's
// own answer quotes the whole params object. initialize leaves capabilities
// out: the library decodes them into an unexported type.
var paramsDecoders = map[string]func([]byte) error{
	"tools/call":               decodeParams[mcp.CallToolParamsRaw],
	"resources/read":           decodeParams[mcp.ReadResourceParams],
	"initialize":               decodeParams[initializeWithoutCapabilities],
	"ping":                     decodeParams[mcp.PingParams],
	"server/discover":          decodeParams[mcp.DiscoverParams],
	"tools/list":               decodeParams[mcp.ListToolsParams],
	"resources/list":           decodeParams[mcp.ListResourcesParams],
	"resources/templates/list": decodeParams[mcp.ListResourceTemplatesParams],
	"resources/subscribe":      decodeParams[mcp.SubscribeParams],
	"resources/unsubscribe":    decodeParams[mcp.UnsubscribeParams],
	"subscriptions/listen":     decodeParams[mcp.SubscriptionsListenParams],
	"prompts/list":             decodeParams[mcp.ListPromptsParams],
	"prompts/get":              decodeParams[mcp.GetPromptParams],
	"completion/complete":      decodeParams[mcp.CompleteParams],
	// The SDK still answers these deprecated methods during the deprecation
	// window, so their params are checked like any other.
	"logging/setLevel":                 decodeParams[mcp.SetLoggingLevelParams], //nolint:staticcheck // SA1019: method still served; see comment above
	"notifications/initialized":        decodeParams[mcp.InitializedParams],
	"notifications/cancelled":          decodeParams[mcp.CancelledParams],
	"notifications/progress":           decodeParams[mcp.ProgressNotificationParams],
	"notifications/roots/list_changed": decodeParams[mcp.RootsListChangedParams], //nolint:staticcheck // SA1019: method still served; see comment above
}

type initializeWithoutCapabilities struct {
	mcp.InitializeParams
	Capabilities segjson.RawMessage `json:"capabilities"`
}

func decodeParams[T any](raw []byte) error {
	var p *T
	_, err := segjson.Parse(raw, &p, segjson.DontMatchCaseInsensitiveStructFields)
	return err
}
