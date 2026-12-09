package adapters

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ehmo/gum/internal/catalog"
	"github.com/ehmo/gum/internal/dispatch"
)

func TestEncodePathParamEscapesColonsAndSlashes(t *testing.T) {
	got := encodePathParam("sc-creator-profile:tiktok.com/user/xyz")
	want := "sc-creator-profile%3Atiktok.com%2Fuser%2Fxyz"
	if got != want {
		t.Errorf("encodePathParam = %q; want %q", got, want)
	}
	if got2 := encodeReservedPathParam("people/c123\r\n?foo=1#bar baz"); got2 != "people/c123%3Ffoo=1%23bar%20baz" {
		t.Errorf("encodeReservedPathParam = %q", got2)
	}
}

func TestStripCredsOnSchemeDowngradeAndCrossHost(t *testing.T) {
	originURL, _ := url.Parse("https://www.googleapis.com/v1/test?key=secret")
	originReq := &http.Request{URL: originURL}

	// Same-host HTTPS -> HTTP downgrade must strip Authorization, API key, and quota project.
	downURL, _ := url.Parse("http://www.googleapis.com/v1/test?key=secret&q=1")
	downReq := &http.Request{
		URL: downURL,
		Header: http.Header{
			"Authorization":       {"Bearer tok"},
			"X-Goog-Api-Key":      {"secret"},
			"X-Goog-User-Project": {"proj"},
		},
	}
	if err := stripCredsOnCrossHostRedirect(downReq, []*http.Request{originReq}); err != nil {
		t.Fatalf("stripCredsOnCrossHostRedirect: %v", err)
	}
	if downReq.Header.Get("Authorization") != "" || downReq.Header.Get("X-Goog-Api-Key") != "" || downReq.Header.Get("X-Goog-User-Project") != "" {
		t.Errorf("headers leaked on downgrade: %v", downReq.Header)
	}
	if downReq.URL.Query().Has("key") || downReq.URL.Query().Get("q") != "1" {
		t.Errorf("query after downgrade = %q; want q=1 without key", downReq.URL.RawQuery)
	}
}

func TestTypedRestSDKQueryJoinAndTerminalErrorAfter5xx(t *testing.T) {
	var attempts atomic.Int32
	var gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"transient"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("x", 1024)))
	}))
	defer srv.Close()

	ex := NewTypedRestSDK()
	ex.AllowCredentialHostForTest(srv.URL)
	ex.MaxResponseBytes = 64

	rv := &dispatch.ResolvedVariant{
		Variant: &catalog.Variant{
			Binding: &catalog.Binding{
				HTTP: &catalog.HTTPBinding{
					Method: "GET",
					Path:   srv.URL + "/v1/items?alt=json",
				},
			},
		},
	}
	_, err := ex.Execute(context.Background(), &dispatch.Invocation{
		OpID: "test.op",
		Args: map[string]any{"pageSize": 10},
	}, rv, &dispatch.Credentials{Token: "tok"})
	if err == nil {
		t.Fatal("expected RESPONSE_TOO_LARGE error")
	}
	var se *dispatch.StructuredError
	if !errors.As(err, &se) || se.ErrCode != dispatch.ErrCodeResponseTooLarge {
		t.Fatalf("err = %T (%v); want StructuredError(%s) instead of stale 5xx", err, err, dispatch.ErrCodeResponseTooLarge)
	}
	if !strings.Contains(gotRawQuery, "alt=json") || !strings.Contains(gotRawQuery, "pageSize=10") {
		t.Errorf("RawQuery = %q; want both alt=json and pageSize=10", gotRawQuery)
	}
}
