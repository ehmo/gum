package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ehmo/gum/internal/adapters"
	"github.com/ehmo/gum/internal/auth"
	"github.com/ehmo/gum/internal/catalog"
	"github.com/ehmo/gum/internal/dispatch"
)

// TestSearchConsoleSearchAnalyticsQuery proves that the full dispatch path
// supports the Search Console searchanalytics.query POST: the JSON body lands
// at the upstream with Content-Type=application/json and the Bearer token from
// the (fake) ADC resolver is attached.
//
// This is the canonical "Search Console works end-to-end" smoke test.
func TestSearchConsoleSearchAnalyticsQuery(t *testing.T) {
	var gotAuth string
	var gotPath string
	var gotMethod string
	var gotContentType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"rows":[{"keys":["claude code"],"clicks":42,"impressions":314}]}`))
	}))
	defer srv.Close()

	// Catalog mirrors the real searchconsole.searchanalytics.query shape but
	// points at the test server.
	cat := &catalog.Catalog{
		CatalogSchemaVersion: 1,
		Ops: []catalog.Op{{
			OpID:             "searchconsole.searchanalytics.query",
			OpSchemaVersion:  1,
			Title:            "Query search analytics",
			Summary:          "test",
			DefaultVariantID: "searchconsole.v1.rest.searchanalytics.query",
			Variants: []catalog.Variant{{
				VariantID:            "searchconsole.v1.rest.searchanalytics.query",
				VariantSchemaVersion: 1,
				Stability:            catalog.StabilityStable,
				InterfaceKind:        catalog.InterfaceKindDiscoveryREST,
				BackendKind:          catalog.BackendKindTypedRestSDK,
				RiskClass:            catalog.RiskClassRead,
				AuthStrategy:         catalog.AuthStrategyBYOOAuth,
				Scopes:               []string{"https://www.googleapis.com/auth/webmasters.readonly"},
				Binding: &catalog.Binding{
					BindingSchemaVersion: 1,
					AdapterKey:           "rest.typed-rest-sdk",
					OperationKey:         "searchconsole.searchanalytics.query",
					HTTP: &catalog.HTTPBinding{
						Method: "POST",
						Path:   srv.URL + "/webmasters/v3/sites/{siteUrl}/searchAnalytics/query",
					},
				},
			}},
		}},
	}

	ex := adapters.NewTypedRestSDK()
	ex.AllowCredentialHostForTest(srv.URL)

	disp := dispatch.NewDispatcherWithConfig(
		cat,
		map[string]dispatch.Adapter{"rest.typed-rest-sdk": ex},
		dispatch.DispatcherConfig{
			Auth: &auth.CompositeResolver{BYO: &fakeADC{token: "tok-sc"}},
			Policy: dispatch.ProfilePolicy{
				AllowedScopes: []string{"https://www.googleapis.com/auth/webmasters.readonly"},
			},
		},
	)

	shaped, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID: "searchconsole.searchanalytics.query",
		Args: map[string]any{
			"siteUrl": "sc-domain:example.com",
			"body": map[string]any{
				"startDate":  "2026-04-01",
				"endDate":    "2026-04-30",
				"dimensions": []string{"query"},
				"rowLimit":   10,
			},
		},
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if gotMethod != "POST" {
		t.Errorf("HTTP method = %q, want POST", gotMethod)
	}
	if !strings.Contains(gotPath, "/webmasters/v3/sites/") || !strings.HasSuffix(gotPath, "/searchAnalytics/query") {
		t.Errorf("HTTP path = %q, want /webmasters/v3/sites/<siteUrl>/searchAnalytics/query", gotPath)
	}
	if !strings.Contains(gotPath, "sc-domain%3Aexample.com") && !strings.Contains(gotPath, "sc-domain:example.com") {
		t.Errorf("HTTP path = %q, must contain (escaped) siteUrl", gotPath)
	}
	if gotAuth != "Bearer tok-sc" {
		t.Errorf("Authorization = %q, want Bearer tok-sc", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("decode forwarded body: %v\nbody=%s", err, gotBody)
	}
	if decoded["startDate"] != "2026-04-01" || decoded["endDate"] != "2026-04-30" {
		t.Errorf("body did not preserve date range: %v", decoded)
	}
	if !strings.Contains(string(shaped.Body), "claude code") {
		t.Errorf("response body did not flow through dispatcher: %s", shaped.Body)
	}
}

// TestSearchConsoleSitesListReachesUpstream proves a GET op (read) flows end-to-end
// — Bearer token attached, query params preserved, no JSON body sent.
func TestSearchConsoleSitesListReachesUpstream(t *testing.T) {
	var gotMethod string
	var gotAuth string
	var gotBodyLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBodyLen = len(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"siteEntry":[{"siteUrl":"sc-domain:example.com","permissionLevel":"siteOwner"}]}`))
	}))
	defer srv.Close()

	cat := &catalog.Catalog{
		CatalogSchemaVersion: 1,
		Ops: []catalog.Op{{
			OpID:             "searchconsole.sites.list",
			OpSchemaVersion:  1,
			Title:            "List Search Console properties",
			Summary:          "test",
			DefaultVariantID: "searchconsole.v1.rest.sites.list",
			Variants: []catalog.Variant{{
				VariantID:            "searchconsole.v1.rest.sites.list",
				VariantSchemaVersion: 1,
				Stability:            catalog.StabilityStable,
				InterfaceKind:        catalog.InterfaceKindDiscoveryREST,
				BackendKind:          catalog.BackendKindTypedRestSDK,
				RiskClass:            catalog.RiskClassRead,
				AuthStrategy:         catalog.AuthStrategyBYOOAuth,
				Scopes:               []string{"https://www.googleapis.com/auth/webmasters.readonly"},
				Binding: &catalog.Binding{
					BindingSchemaVersion: 1,
					AdapterKey:           "rest.typed-rest-sdk",
					OperationKey:         "searchconsole.sites.list",
					HTTP: &catalog.HTTPBinding{
						Method: "GET",
						Path:   srv.URL + "/webmasters/v3/sites",
					},
				},
			}},
		}},
	}

	ex := adapters.NewTypedRestSDK()
	ex.AllowCredentialHostForTest(srv.URL)

	disp := dispatch.NewDispatcherWithConfig(
		cat,
		map[string]dispatch.Adapter{"rest.typed-rest-sdk": ex},
		dispatch.DispatcherConfig{
			Auth: &auth.CompositeResolver{BYO: &fakeADC{token: "tok-list"}},
			Policy: dispatch.ProfilePolicy{
				AllowedScopes: []string{"https://www.googleapis.com/auth/webmasters.readonly"},
			},
		},
	)

	shaped, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID: "searchconsole.sites.list",
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if gotMethod != "GET" {
		t.Errorf("HTTP method = %q, want GET", gotMethod)
	}
	if gotAuth != "Bearer tok-list" {
		t.Errorf("Authorization = %q, want Bearer tok-list", gotAuth)
	}
	if gotBodyLen != 0 {
		t.Errorf("GET sent a request body of %d bytes; should be empty", gotBodyLen)
	}
	if !strings.Contains(string(shaped.Body), "sc-domain:example.com") {
		t.Errorf("response did not flow through dispatcher: %s", shaped.Body)
	}
}

// TestSearchConsoleGenerativeAIAndPlatformProperties proves end-to-end support
// for the December 2026 Search Console API additions:
//   - scope: "generativeAi" and type: "webMultimodal" in searchanalytics.query
//   - responses omitting position and empty-row responses when no AI impressions exist
//   - platformProperty metadata in sites.list and sites.get
//   - RFC 6570 percent-encoding of sc-creator-profile:... siteUrl values (both
//     ':' -> %3A and '/' -> %2F) on the wire.
func TestSearchConsoleGenerativeAIAndPlatformProperties(t *testing.T) {
	var gotRequestURIs []string
	var gotBodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURIs = append(gotRequestURIs, r.RequestURI)
		b, _ := io.ReadAll(r.Body)
		if len(b) > 0 {
			var decoded map[string]any
			_ = json.Unmarshal(b, &decoded)
			gotBodies = append(gotBodies, decoded)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/webmasters/v3/sites":
			_, _ = w.Write([]byte(`{"siteEntry":[{"siteUrl":"sc-domain:example.com","permissionLevel":"siteOwner"},{"siteUrl":"sc-creator-profile:tiktok.com/user/xyz","permissionLevel":"siteOwner","platformProperty":{"platform":"tiktok","handle":"@creator"}}]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/webmasters/v3/sites/"):
			_, _ = w.Write([]byte(`{"siteUrl":"sc-creator-profile:tiktok.com/user/xyz","permissionLevel":"siteOwner","platformProperty":{"platform":"tiktok","handle":"@creator"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/searchAnalytics/query"):
			// If type == "discover", simulate no generative AI impressions (no rows key).
			var reqBody map[string]any
			_ = json.Unmarshal(b, &reqBody)
			if reqBody["type"] == "discover" {
				_, _ = w.Write([]byte(`{"responseAggregationType":"byPage"}`))
				return
			}
			_, _ = w.Write([]byte(`{"rows":[{"keys":["https://example.com/guide"],"clicks":420,"impressions":12500,"ctr":0.0336}],"responseAggregationType":"byPage"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	makeOp := func(opID, method, path string, fields []catalog.RequestField) catalog.Op {
		return catalog.Op{
			OpID:             opID,
			OpSchemaVersion:  1,
			Title:            opID,
			Summary:          opID,
			DefaultVariantID: opID + ".v1",
			RequestFields:    fields,
			Variants: []catalog.Variant{{
				VariantID:            opID + ".v1",
				VariantSchemaVersion: 1,
				Stability:            catalog.StabilityStable,
				InterfaceKind:        catalog.InterfaceKindDiscoveryREST,
				BackendKind:          catalog.BackendKindTypedRestSDK,
				RiskClass:            catalog.RiskClassRead,
				AuthStrategy:         catalog.AuthStrategyBYOOAuth,
				Scopes:               []string{"https://www.googleapis.com/auth/webmasters.readonly"},
				Binding: &catalog.Binding{
					BindingSchemaVersion: 1,
					AdapterKey:           "rest.typed-rest-sdk",
					OperationKey:         opID,
					HTTP:                 &catalog.HTTPBinding{Method: method, Path: srv.URL + path},
				},
			}},
		}
	}

	cat := &catalog.Catalog{
		CatalogSchemaVersion: 1,
		Ops: []catalog.Op{
			makeOp("searchconsole.sites.list", "GET", "/webmasters/v3/sites", nil),
			makeOp("searchconsole.sites.get", "GET", "/webmasters/v3/sites/{siteUrl}", []catalog.RequestField{
				{Name: "siteUrl", Location: catalog.RequestFieldPath, Type: "string", Required: true},
			}),
			makeOp("searchconsole.searchanalytics.query", "POST", "/webmasters/v3/sites/{siteUrl}/searchAnalytics/query", []catalog.RequestField{
				{Name: "siteUrl", Location: catalog.RequestFieldPath, Type: "string", Required: true},
				{Name: "startDate", Location: catalog.RequestFieldBody, Type: "string", Required: true},
				{Name: "endDate", Location: catalog.RequestFieldBody, Type: "string", Required: true},
				{Name: "type", Location: catalog.RequestFieldBody, Type: "string", Enum: []string{"web", "webMultimodal", "discover"}},
				{Name: "scope", Location: catalog.RequestFieldBody, Type: "string", Enum: []string{"overall", "generativeAi"}},
				{Name: "dimensions", Location: catalog.RequestFieldBody, Type: "array", ItemType: "string", Enum: []string{"date", "query", "page", "country", "device", "searchAppearance", "hour", "brandedClassification"}},
			}),
		},
	}

	ex := adapters.NewTypedRestSDK()
	ex.AllowCredentialHostForTest(srv.URL)
	disp := dispatch.NewDispatcherWithConfig(
		cat,
		map[string]dispatch.Adapter{"rest.typed-rest-sdk": ex},
		dispatch.DispatcherConfig{
			Auth: &auth.CompositeResolver{BYO: &fakeADC{token: "tok-sc"}},
			Policy: dispatch.ProfilePolicy{
				AllowedScopes: []string{"https://www.googleapis.com/auth/webmasters.readonly"},
			},
		},
	)

	// 1. sites.list returns platformProperty intact.
	listed, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID:   "searchconsole.sites.list",
		Format: "json",
	})
	if err != nil {
		t.Fatalf("sites.list: %v", err)
	}
	if !strings.Contains(string(listed.Body), `"platformProperty"`) || !strings.Contains(string(listed.Body), `"tiktok"`) || !strings.Contains(string(listed.Body), `"@creator"`) {
		t.Errorf("sites.list missing platformProperty metadata: %s", listed.Body)
	}

	// 2. sites.get encodes sc-creator-profile:tiktok.com/user/xyz as %3A and %2F on the wire.
	gotSite, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID:   "searchconsole.sites.get",
		Format: "json",
		Args:   map[string]any{"siteUrl": "sc-creator-profile:tiktok.com/user/xyz"},
	})
	if err != nil {
		t.Fatalf("sites.get: %v", err)
	}
	if !strings.Contains(string(gotSite.Body), `"@creator"`) {
		t.Errorf("sites.get body = %s", gotSite.Body)
	}
	wantEncoded := "/webmasters/v3/sites/sc-creator-profile%3Atiktok.com%2Fuser%2Fxyz"
	if gotRequestURIs[1] != wantEncoded {
		t.Errorf("sites.get wire URI = %q; want %q", gotRequestURIs[1], wantEncoded)
	}

	// 3. searchanalytics.query with platform property + scope=generativeAi + type=webMultimodal.
	aiResp, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID:   "searchconsole.searchanalytics.query",
		Format: "json",
		Args: map[string]any{
			"siteUrl": "sc-creator-profile:tiktok.com/user/xyz",
			"body": map[string]any{
				"startDate":  "2026-11-01",
				"endDate":    "2026-11-30",
				"type":       "webMultimodal",
				"scope":      "generativeAi",
				"dimensions": []string{"page"},
			},
		},
	})
	if err != nil {
		t.Fatalf("searchanalytics.query (generativeAi): %v", err)
	}
	wantQueryURI := wantEncoded + "/searchAnalytics/query"
	if gotRequestURIs[2] != wantQueryURI {
		t.Errorf("searchanalytics.query wire URI = %q; want %q", gotRequestURIs[2], wantQueryURI)
	}
	if gotBodies[0]["scope"] != "generativeAi" || gotBodies[0]["type"] != "webMultimodal" {
		t.Errorf("forwarded body = %v; want scope=generativeAi type=webMultimodal", gotBodies[0])
	}
	if !strings.Contains(string(aiResp.Body), `"clicks":420`) {
		t.Errorf("generativeAi response missing clicks: %s", aiResp.Body)
	}

	// 4. Empty-row generative AI response (no impressions) succeeds cleanly.
	emptyResp, err := disp.Dispatch(context.Background(), &dispatch.Invocation{
		OpID:   "searchconsole.searchanalytics.query",
		Format: "json",
		Args: map[string]any{
			"siteUrl": "sc-domain:example.com",
			"body": map[string]any{
				"startDate": "2026-11-01",
				"endDate":   "2026-11-30",
				"type":      "discover",
				"scope":     "generativeAi",
			},
		},
	})
	if err != nil {
		t.Fatalf("searchanalytics.query (empty discover): %v", err)
	}
	if !strings.Contains(string(emptyResp.Body), `"byPage"`) {
		t.Errorf("empty discover response = %s", emptyResp.Body)
	}
}

// TestSearchConsoleEmbeddedEnumValidation verifies CLI enum normalization and
// rejection for the new scope, webMultimodal, and dimensions choices on the
// shipped embedded catalog.
func TestSearchConsoleEmbeddedEnumValidation(t *testing.T) {
	fields := lookupRequestFields("searchconsole.searchanalytics.query")
	if len(fields) == 0 {
		t.Fatal("embedded catalog missing request fields for searchconsole.searchanalytics.query")
	}

	args := map[string]any{
		"siteUrl":    "sc-creator-profile:youtube.com/channel/UC123",
		"startDate":  "2026-11-01",
		"endDate":    "2026-11-30",
		"scope":      "generativeai",
		"type":       "webmultimodal",
		"dimensions": []any{"page", "brandedclassification"},
	}
	if err := validateEnumArgs(args, fields); err != nil {
		t.Fatalf("validateEnumArgs valid args: %v", err)
	}
	if args["scope"] != "generativeAi" {
		t.Errorf("scope normalized to %q; want generativeAi", args["scope"])
	}
	if args["type"] != "webMultimodal" {
		t.Errorf("type normalized to %q; want webMultimodal", args["type"])
	}
	dims := args["dimensions"].([]any)
	if dims[1] != "brandedClassification" {
		t.Errorf("dimensions[1] normalized to %q; want brandedClassification", dims[1])
	}

	bad := map[string]any{"scope": "ai_only"}
	if err := validateEnumArgs(bad, fields); err == nil {
		t.Fatal("validateEnumArgs accepted invalid scope=ai_only")
	}
}
