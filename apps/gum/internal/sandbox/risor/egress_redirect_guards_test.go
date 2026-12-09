package risor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPGetRejectsRedirectLoopsAndSchemeDowngrade(t *testing.T) {
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
	}))
	defer loopSrv.Close()

	_, err := Run(context.Background(), `gum_http_get("`+loopSrv.URL+`/a")`, Options{
		AllowedHosts:       []string{"127.0.0.1"},
		AllowInsecureHTTP:  true,
		AllowPrivateEgress: true,
	})
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("redirect loop err = %v; want stopped after 10 redirects", err)
	}

	// Non-http/https redirect scheme is rejected even when AllowInsecureHTTP is true.
	badSchemeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://127.0.0.1/file", http.StatusFound)
	}))
	defer badSchemeSrv.Close()
	_, err = Run(context.Background(), `gum_http_get("`+badSchemeSrv.URL+`/a")`, Options{
		AllowedHosts:       []string{"127.0.0.1"},
		AllowInsecureHTTP:  true,
		AllowPrivateEgress: true,
	})
	if err == nil || !strings.Contains(err.Error(), "EGRESS_SCHEME_DENIED") {
		t.Fatalf("bad redirect scheme err = %v; want EGRESS_SCHEME_DENIED", err)
	}
}
