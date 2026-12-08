package safehttp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// Transient matches the error chain, not its text. Every case that the old
// text match ("connection reset", "EOF", timeouts) retried still retries.
func TestTransient(t *testing.T) {
	wrapURL := func(err error) error { return &url.Error{Op: "Get", URL: "https://example.test/x", Err: err} }
	reset := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"connection reset", wrapURL(reset), true},
		{"bare reset errno", syscall.ECONNRESET, true},
		{"eof", wrapURL(io.EOF), true},
		{"unexpected eof", fmt.Errorf("read body: %w", io.ErrUnexpectedEOF), true},
		{"net timeout", wrapURL(timeoutErr{}), true},
		{"deadline", wrapURL(context.DeadlineExceeded), true},
		{"refused", wrapURL(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), false},
		{"policy", safehttp.ErrNotAllowed, false},
		{"plain", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := safehttp.Transient(tc.err); got != tc.want {
				t.Fatalf("Transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
