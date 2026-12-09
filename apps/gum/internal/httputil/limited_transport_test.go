package httputil_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ehmo/gum/internal/httputil"
)

// TestLimitedTransportCapsBody pins the OOM guard: a body larger than the cap
// fails the read instead of buffering unboundedly.
func TestLimitedTransportCapsBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
	}))
	defer srv.Close()

	c := &http.Client{Transport: &httputil.LimitedTransport{MaxBytes: 100}}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("reading a 1000-byte body through a 100-byte cap should error")
	}
}

// TestCappedClientUnderCapOK confirms a normal (under-cap) response reads fine
// and the body is intact.
func TestCappedClientUnderCapOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("small body"))
	}))
	defer srv.Close()

	resp, err := httputil.CappedClient(nil).Get(srv.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "small body" {
		t.Fatalf("under-cap read: b=%q err=%v", b, err)
	}
}

func TestLimitedTransportExactCapAndErrorWrap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/exact" {
			_, _ = w.Write([]byte("12345"))
			return
		}
		_, _ = w.Write([]byte("123456"))
	}))
	defer srv.Close()

	c := &http.Client{Transport: &httputil.LimitedTransport{MaxBytes: 5}}
	resp, err := c.Get(srv.URL + "/exact")
	if err != nil {
		t.Fatalf("Get exact: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(b) != "12345" {
		t.Fatalf("exact cap read: b=%q err=%v; want 12345 nil", b, err)
	}

	resp2, err := c.Get(srv.URL + "/over")
	if err != nil {
		t.Fatalf("Get over: %v", err)
	}
	_, err = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if !errors.Is(err, httputil.ErrResponseTooLarge) {
		t.Fatalf("over-cap err = %v; want errors.Is(_, ErrResponseTooLarge)", err)
	}

	// Exact cap with chunked-like reader returning (5, nil) then (0, io.EOF).
	chunked := &http.Client{Transport: &httputil.LimitedTransport{
		Inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       &splitExactReader{data: []byte("12345")},
			}, nil
		}),
		MaxBytes: 5,
	}}
	resp3, err := chunked.Get("http://example.invalid")
	if err != nil {
		t.Fatalf("Get chunked exact: %v", err)
	}
	got3, err := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if err != nil || string(got3) != "12345" {
		t.Fatalf("chunked exact = (%q, %v); want (12345, nil)", got3, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type splitExactReader struct {
	data []byte
	done bool
}

func (r *splitExactReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	n := copy(p, r.data)
	return n, nil
}

func (r *splitExactReader) Close() error { return nil }
