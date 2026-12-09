package akf

import (
	"net/http"
	"net/url"
	"testing"
)

type countingTransport struct {
	http.RoundTripper
	closes int
}

func (c *countingTransport) CloseIdleConnections() { c.closes++ }

// Close releases connections only on a transport the client built itself,
// never on the caller's transport or on http.DefaultTransport.
func TestCloseIdleConnectionsOnlyOnOwnedTransport(t *testing.T) {
	target := &url.URL{Scheme: "https", Host: "akf.example"}
	user := &countingTransport{RoundTripper: http.DefaultTransport}
	hc := newHTTPClient(&http.Client{Transport: user}, target, nil, "test")
	hc.CloseIdleConnections()
	if user.closes != 0 {
		t.Fatal("the caller's transport was closed")
	}
	own := newHTTPClient(nil, target, nil, "test")
	at, ok := own.Transport.(*authTransport)
	if !ok || !at.owned || at.base == http.DefaultTransport {
		t.Fatalf("default transport not cloned: %+v", own.Transport)
	}
	own.CloseIdleConnections()
}
