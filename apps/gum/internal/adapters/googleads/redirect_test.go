package googleads

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ehmo/gum/internal/dispatch"
)

func TestStripAdsCredsOnRedirect(t *testing.T) {
	originURL, _ := url.Parse("https://googleads.googleapis.com/v24/customers/1:search")
	origin := &http.Request{URL: originURL}

	// Same host & https preserves headers.
	sameReq := &http.Request{
		URL:    originURL,
		Header: http.Header{"Developer-Token": {"tok"}, "Login-Customer-Id": {"123"}, "Authorization": {"Bearer a"}},
	}
	if err := stripAdsCredsOnRedirect(sameReq, []*http.Request{origin}); err != nil {
		t.Fatalf("same host err: %v", err)
	}
	if sameReq.Header.Get("developer-token") != "tok" {
		t.Error("same-host https redirect stripped developer-token")
	}

	// Empty via is a no-op.
	if err := stripAdsCredsOnRedirect(sameReq, nil); err != nil {
		t.Fatalf("empty via err: %v", err)
	}

	// Cross-host strips developer-token and login-customer-id.
	crossURL, _ := url.Parse("https://evil.example/v24")
	crossReq := &http.Request{
		URL:    crossURL,
		Header: http.Header{"Developer-Token": {"tok"}, "Login-Customer-Id": {"123"}},
	}
	if err := stripAdsCredsOnRedirect(crossReq, []*http.Request{origin}); err != nil {
		t.Fatalf("cross host err: %v", err)
	}
	if crossReq.Header.Get("developer-token") != "" || crossReq.Header.Get("login-customer-id") != "" {
		t.Errorf("cross-host leaked headers: %v", crossReq.Header)
	}

	// HTTPS -> HTTP downgrade strips Authorization too.
	downURL, _ := url.Parse("http://googleads.googleapis.com/v24")
	downReq := &http.Request{
		URL:    downURL,
		Header: http.Header{"Developer-Token": {"tok"}, "Authorization": {"Bearer a"}},
	}
	if err := stripAdsCredsOnRedirect(downReq, []*http.Request{origin}); err != nil {
		t.Fatalf("downgrade err: %v", err)
	}
	if downReq.Header.Get("Authorization") != "" || downReq.Header.Get("developer-token") != "" {
		t.Errorf("downgrade leaked headers: %v", downReq.Header)
	}

	// >= 10 hops rejected.
	if err := stripAdsCredsOnRedirect(sameReq, make([]*http.Request, 10)); err == nil {
		t.Fatal("expected error after 10 redirects")
	}
}

func TestGoogleAdsCapBreachReturnsResponseTooLargeAndBackoffCapsOverflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 128)))
	}))
	defer srv.Close()

	a := NewAdapter(func() string { return "DEV" })
	a.BaseURL = srv.URL
	a.MaxResponseBytes = 32

	_, err := a.Execute(context.Background(), &dispatch.Invocation{
		Args: map[string]any{"customerId": "1234567890", "keywords": []any{"gum"}},
	}, rvFor("generateKeywordIdeas"), &dispatch.Credentials{Token: "tok"})
	var se *dispatch.StructuredError
	if !errors.As(err, &se) || se.ErrCode != dispatch.ErrCodeResponseTooLarge {
		t.Fatalf("cap err = %T (%v); want StructuredError(%s)", err, err, dispatch.ErrCodeResponseTooLarge)
	}

	// Large attempt count must saturate at maxBackoff, never overflow negative.
	if got := a.backoff(40, ""); got != maxBackoff {
		t.Errorf("backoff(40) = %v; want %v", got, maxBackoff)
	}
	a.backoffBase = 10 * time.Second
	if got := a.backoff(4, ""); got != maxBackoff {
		t.Errorf("backoff(4, 10s) = %v; want %v", got, maxBackoff)
	}
}
