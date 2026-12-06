package audit

import "context"

// Reader identifies who a knowledge read is attributed to in query_logs. The
// transport sets it from the authenticated credential, never from the request.
type Reader struct {
	Actor  string
	Role   string
	Client string
}

type readerKey struct{}

// WithReader attaches the authenticated reader to ctx.
func WithReader(ctx context.Context, r Reader) context.Context {
	return context.WithValue(ctx, readerKey{}, r)
}

// ReaderFrom returns the reader attached by WithReader.
func ReaderFrom(ctx context.Context) (Reader, bool) {
	r, ok := ctx.Value(readerKey{}).(Reader)
	return r, ok
}

// ReaderActor is the actor recorded for a principal: its actor id, or
// role:<role> when the credential has none.
func ReaderActor(actorID, role string) string {
	if actorID != "" {
		return actorID
	}
	if role != "" {
		return "role:" + role
	}
	return ""
}
