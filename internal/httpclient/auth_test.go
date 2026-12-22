package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// recordingTransport answers 200 to every request, and keeps the Authorization header sent to
// each host.
type recordingTransport struct {
	authorizations map[string]string
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.authorizations[req.URL.Host] = req.Header.Get("Authorization")
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
}

func TestWithAuthorizationOnlyToTheServer(t *testing.T) {
	transport := &recordingTransport{authorizations: map[string]string{}}
	client := NewClientHttp(
		WithBaseURL("https://registry.example.com"),
		WithAllowSubdomain(true),
		WithAuthorization(func(context.Context) (string, error) { return "Basic secret", nil }),
	)
	client.httpClient.Transport = transport

	for _, path := range []string{"/products", "https://REGISTRY.example.com/a", "https://cdn.registry.example.com/file"} {
		resp, err := client.Get(context.Background(), path, &RequestOptions{NoRetry: true})
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
	}
	if got := transport.authorizations["registry.example.com"]; got != "Basic secret" {
		t.Errorf("the server received Authorization %q, want the credentials", got)
	}
	if got := transport.authorizations["REGISTRY.example.com"]; got != "Basic secret" {
		t.Errorf("the server, in capitals, received Authorization %q, want the credentials", got)
	}
	if got := transport.authorizations["cdn.registry.example.com"]; got != "" {
		t.Errorf("a subdomain received Authorization %q, want none", got)
	}
}

func TestWithAuthorizationError(t *testing.T) {
	failure := errors.New("no token yet")
	client := NewClientHttp(
		WithBaseURL("https://registry.example.com"),
		WithAuthorization(func(context.Context) (string, error) { return "", failure }),
	)
	if _, err := client.Get(context.Background(), "/products", nil); !errors.Is(err, failure) {
		t.Errorf("err = %v, want %v", err, failure)
	}
}
