// Package adapters holds backend executors (typed-rest-sdk, code-runner, ...) per spec.md §14.
//
// Executors only — no policy. Dispatch lifecycle in internal/dispatch decides what to call.
package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/ehmo/gum/internal/dispatch"
	"github.com/ehmo/gum/internal/httputil"
)

// BodyArgKey is the reserved Invocation.Args key carrying a JSON request body
// for POST/PUT/PATCH. The value may be a map/struct (will be json-marshalled),
// a string (sent verbatim as UTF-8), or a []byte (sent verbatim). For GET/DELETE
// the key is ignored — it is never serialised into the query string.
const BodyArgKey = "body"

// UpstreamError wraps a non-2xx response from a Google API endpoint with both
// the HTTP-layer status and the Google API error envelope fields.
type UpstreamError struct {
	// HTTPStatus is the HTTP response status code (e.g. 503).
	HTTPStatus int
	// GoogleCode is the numeric Google API error code (from error.code in the JSON body).
	GoogleCode string
	// GoogleStatus is the string status token (from error.status, e.g. "UNAVAILABLE").
	GoogleStatus string
	// Message is the human-readable error message from the Google API error body.
	Message   string
	RequestID string   `json:",omitempty"`
	Details   []string `json:",omitempty"`
	// RetryAfterMillis is the parsed Retry-After header in milliseconds, or 0
	// when the upstream omitted the header. Populated by parseUpstreamError
	// when HTTPStatus == 429. Surfaced through the dispatch.RetryAfterMsCarrier
	// interface so the dispatch boundary can attach retry_after_ms to the
	// RATE_LIMITED envelope (spec §7).
	RetryAfterMillis int64

	// ErrorReason is the machine-readable refusal reason Google attaches to
	// the failure: google.rpc.ErrorInfo.reason when the API emits one (e.g.
	// "USER_BLOCKED_BY_ADMIN"), otherwise the legacy error.errors[0].reason
	// token older APIs still ship (e.g. Drive v3's "domainPolicy"). Empty
	// when the body carried neither.
	ErrorReason string `json:",omitempty"`
	// ErrorDomain scopes ErrorReason. ErrorInfo domains are service names
	// such as "googleapis.com"; the legacy array uses "global".
	ErrorDomain string `json:",omitempty"`
	// OpID and AuthStrategy name the invocation that hit the refusal. They
	// are not part of the upstream body; parseUpstreamError copies them off
	// the invocation so AsStructuredError can build an op-scoped
	// setup_command without a second catalog lookup.
	OpID         string `json:",omitempty"`
	AuthStrategy string `json:",omitempty"`

	// rawBody is the verbatim non-2xx response body. It is unexported so the
	// struct's JSON shape is unchanged, and it is read back through
	// UpstreamBody() so dispatch can artifact the real upstream payload when
	// tee_mode = "failures" fires.
	rawBody []byte
}

// UpstreamBody satisfies dispatch.UpstreamBodyCarrier. It returns the verbatim
// non-2xx response body, or nil when the failure carried none.
func (e *UpstreamError) UpstreamBody() []byte { return e.rawBody }

func (e *UpstreamError) Error() string {
	msg := fmt.Sprintf("upstream error HTTP %d (%s/%s): %s", e.HTTPStatus, e.GoogleStatus, e.GoogleCode, e.Message)
	if e.RequestID != "" {
		msg += " (requestId=" + e.RequestID + ")"
	}
	if len(e.Details) > 0 {
		msg += ": " + strings.Join(e.Details, "; ")
	}
	return msg
}

// HTTPStatusCode satisfies dispatch.HTTPStatuser so the dispatch boundary can
// map HTTP 429 responses to ErrCodeRateLimited without importing
// internal/adapters (adapters → dispatch is the allowed direction).
func (e *UpstreamError) HTTPStatusCode() int { return e.HTTPStatus }

// RetryAfterMs satisfies dispatch.RetryAfterMsCarrier so the dispatch boundary
// can copy the Retry-After hint onto the RATE_LIMITED envelope as
// retry_after_ms (spec §7). Returns 0 when no Retry-After was present.
func (e *UpstreamError) RetryAfterMs() int64 { return e.RetryAfterMillis }

// TypedRestSDK is the adapter for backend_kind = "typed-rest-sdk".
//
// It builds and fires HTTP requests against Google REST APIs using the HTTP binding
// from the catalog variant. It implements exponential back-off (via cenkalti/backoff)
// and honours Retry-After headers.
//
// All fields are injectable for testing:
//   - HTTPClient: swap for an httptest.Server-backed client.
//   - Clock: control "now" for token-expiry checks.
//   - SleepFn: intercept sleeps in TestTokenBucketBackoff to measure duration.
type TypedRestSDK struct {
	// HTTPClient is the HTTP client used for all upstream requests.
	// Defaults to &http.Client{Timeout: 30 * time.Second}.
	HTTPClient *http.Client
	// Clock returns the current time. Defaults to time.Now.
	Clock func() time.Time
	// SleepFn waits for d or until ctx is cancelled, returning ctx.Err() on
	// cancel and nil when the full wait elapsed. The default is a timer-based
	// wait that adds no goroutine, so a cancelled call returns immediately with
	// nothing left sleeping in the background (review gum-vcvt). Tests inject a
	// recording/cancelling function.
	SleepFn func(ctx context.Context, d time.Duration) error
	// MaxResponseBytes caps a single response body. 0 = use
	// httputil.DefaultMaxResponseBytes (64 MiB). Negative disables the cap
	// (test-only — never set in production). Per-op overrides live in the
	// catalog variant metadata "max_response_bytes" (handled by resolveCap).
	MaxResponseBytes int64
	// CredentialHostAllowlist extends the default credentialed absolute-URL
	// allowlist. Entries may be hostnames or absolute URLs. Test code uses this
	// for httptest servers; production should normally leave it empty.
	CredentialHostAllowlist []string
	// AllowInsecureCredentialURLs permits http:// credentialed URLs only for
	// explicitly allowlisted hosts. This is for local tests, not production.
	AllowInsecureCredentialURLs bool
}

// stripCredsOnCrossHostRedirect bounds redirects and, on a cross-host hop or
// HTTPS-to-non-HTTPS downgrade, strips credentials from query params and
// headers. Go's net/http already drops Authorization/Cookie on cross-domain
// redirects, but it forwards query params and custom headers verbatim, and it
// keeps Authorization on same-host scheme downgrades.
func stripCredsOnCrossHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	origin := via[0].URL
	sameHost := req.URL.Host == origin.Host
	downgraded := strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")
	if sameHost && !downgraded {
		return nil
	}
	if q := req.URL.Query(); q.Has("key") {
		q.Del("key")
		req.URL.RawQuery = q.Encode()
	}
	req.Header.Del("X-Goog-Api-Key")
	req.Header.Del("X-Goog-User-Project")
	if downgraded {
		req.Header.Del("Authorization")
	}
	return nil
}

// ctxSleep waits for d or until ctx is cancelled, using a single timer and no
// extra goroutine. Returns ctx.Err() on cancellation so the retry loop aborts
// immediately instead of leaving a goroutine sleeping up to maxRetryAfterSeconds
// (review gum-vcvt).
func ctxSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NewTypedRestSDK constructs a TypedRestSDK with production defaults.
func NewTypedRestSDK() *TypedRestSDK {
	return &TypedRestSDK{
		HTTPClient:       &http.Client{Timeout: 30 * time.Second, CheckRedirect: stripCredsOnCrossHostRedirect},
		Clock:            time.Now,
		SleepFn:          ctxSleep,
		MaxResponseBytes: httputil.DefaultMaxResponseBytes,
	}
}

// AllowCredentialHostForTest allows a local httptest URL to receive test
// credentials. It intentionally also enables insecure HTTP for that host.
func (t *TypedRestSDK) AllowCredentialHostForTest(rawURL string) {
	t.CredentialHostAllowlist = append(t.CredentialHostAllowlist, rawURL)
	t.AllowInsecureCredentialURLs = true
}

func (t *TypedRestSDK) resolveRequestURL(resolvedPath string, credentialed bool) (string, error) {
	if strings.HasPrefix(resolvedPath, "http://") || strings.HasPrefix(resolvedPath, "https://") {
		if credentialed {
			if err := t.validateCredentialURL(resolvedPath); err != nil {
				return "", err
			}
		}
		return resolvedPath, nil
	}
	return "https://www.googleapis.com" + resolvedPath, nil
}

func (t *TypedRestSDK) validateCredentialURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("typedrestsdk: parse credentialed URL: %w", err)
	}
	if u.User != nil {
		return fmt.Errorf("typedrestsdk: credentialed absolute URL must not include userinfo")
	}
	if u.Fragment != "" {
		return fmt.Errorf("typedrestsdk: credentialed absolute URL must not include a fragment")
	}
	if u.Scheme != "https" {
		if !t.AllowInsecureCredentialURLs || !t.urlExplicitlyAllowed(u) {
			return fmt.Errorf("typedrestsdk: credentialed absolute URL must use https")
		}
	}
	if !t.credentialURLAllowed(u) {
		return fmt.Errorf("typedrestsdk: credentialed absolute URL host %q is not allowed", u.Hostname())
	}
	return nil
}

func (t *TypedRestSDK) credentialURLAllowed(u *url.URL) bool {
	host := u.Hostname()
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if host == "www.googleapis.com" || strings.HasSuffix(host, ".googleapis.com") {
		return true
	}
	return t.urlExplicitlyAllowed(u)
}

func (t *TypedRestSDK) urlExplicitlyAllowed(target *url.URL) bool {
	host := strings.ToLower(strings.TrimSpace(target.Hostname()))
	port := target.Port()
	for _, entry := range t.CredentialHostAllowlist {
		allowed := strings.ToLower(strings.TrimSpace(entry))
		if allowed == "" {
			continue
		}
		allowedPort := ""
		if u, err := url.Parse(allowed); err == nil && u.Hostname() != "" {
			allowed = strings.ToLower(u.Hostname())
			allowedPort = u.Port()
		} else if h, p, err := net.SplitHostPort(allowed); err == nil {
			allowed = strings.ToLower(h)
			allowedPort = p
		}
		if host == allowed && (allowedPort == "" || port == allowedPort) {
			return true
		}
	}
	return false
}

// pathParamRe matches {name} placeholders in URL path templates.
var pathParamRe = regexp.MustCompile(`\{([^}]+)\}`)

const upperHex = "0123456789ABCDEF"

func isUnreservedByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// encodePathParam applies RFC 6570 §3.2.1 simple expansion: every byte outside
// RFC 3986 unreserved characters is percent-encoded so ':', '/', '@', etc. stay
// inside a single path segment.
func encodePathParam(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isUnreservedByte(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

// encodeReservedPathParam applies RFC 6570 §3.2.3 reserved path expansion for
// {+name} templates: preserves '/' and safe path sub-delims while stripping
// CR/LF and percent-encoding query/fragment/whitespace/unsafe bytes.
func encodeReservedPathParam(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			continue
		}
		if isUnreservedByte(c) || c == '/' || c == ':' || c == '@' || c == '!' ||
			c == '$' || c == '&' || c == '\'' || c == '(' || c == ')' ||
			c == '*' || c == '+' || c == ',' || c == ';' || c == '=' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

// redactURLError strips the request URL from a *url.Error. Credentialed REST
// calls can carry an API key as a `?key=` query param (spec §7 api_key), so a
// transport-level failure (DNS, connection refused, TLS) would otherwise surface
// the full URL — including the key — in the error string shown to the operator
// or forwarded to an MCP/agent client. Redacting keeps the secret out of logs
// and the model context. The wrapped Op/Err are preserved for diagnosis.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = "[redacted]"
	}
	return err
}

// googleErrorBody is the JSON shape of Google API error responses.
type googleErrorBody struct {
	Error struct {
		Code    json.Number `json:"code"`
		Status  string      `json:"status"`
		Message string      `json:"message"`
		Details []struct {
			Type            string `json:"@type"`
			RequestID       string `json:"requestId"`
			Reason          string `json:"reason"`
			Domain          string `json:"domain"`
			FieldViolations []struct {
				Field       string `json:"field"`
				Reason      string `json:"reason"`
				Description string `json:"description"`
			} `json:"fieldViolations"`
		} `json:"details"`
		// Errors is the legacy Google JSON error array. Discovery-era APIs
		// (Drive v3, the Admin SDK) still populate it and emit no ErrorInfo
		// detail, so it is the only place their refusal reason appears.
		Errors []struct {
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

// Execute satisfies dispatch.Adapter for backend_kind = "typed-rest-sdk".
//
// It reads the HTTP binding from rv.Variant.Binding, substitutes path parameters
// from inv.Args, appends query parameters, sets the Authorization header from
// creds.Token, and fires the request. On 5xx it retries with exponential back-off
// up to 3 retries (cenkalti/backoff). On 429 with Retry-After it sleeps (via SleepFn)
// before a single additional retry.
func (t *TypedRestSDK) Execute(ctx context.Context, inv *dispatch.Invocation, rv *dispatch.ResolvedVariant, creds *dispatch.Credentials) (*dispatch.Response, error) {
	if rv.Variant == nil || rv.Variant.Binding == nil || rv.Variant.Binding.HTTP == nil {
		return nil, fmt.Errorf("typedrestsdk: missing HTTP binding for op %s", inv.OpID)
	}

	method := rv.Variant.Binding.HTTP.Method
	pathTemplate := rv.Variant.Binding.HTTP.Path

	// Identify which args are path params. A leading '+' marks RFC 6570 reserved
	// expansion (e.g. {+resourceName}), where the value may contain unescaped
	// '/' — strip it to recover the bare arg name.
	pathParamNames := map[string]bool{}
	for _, m := range pathParamRe.FindAllStringSubmatch(pathTemplate, -1) {
		pathParamNames[strings.TrimPrefix(m[1], "+")] = true
	}

	// Substitute path params.
	resolvedPath := pathParamRe.ReplaceAllStringFunc(pathTemplate, func(placeholder string) string {
		name := placeholder[1 : len(placeholder)-1] // strip { and }
		reserved := strings.HasPrefix(name, "+")
		name = strings.TrimPrefix(name, "+")
		if val, ok := inv.Args[name]; ok {
			s := fmt.Sprintf("%v", val)
			if reserved {
				// {+name}: reserved expansion — preserve '/' and other RFC 6570
				// reserved path chars (e.g. resourceName "people/c123",
				// orgUnitPath "/Eng/BE"), while percent-encoding characters that
				// would break out into query/fragment or fail URL parsing.
				return encodeReservedPathParam(s)
			}
			// Simple path-segment expansion (RFC 6570 §3.2.1): percent-encode
			// every byte outside RFC 3986 unreserved characters so ':' and '/'
			// inside values like sc-creator-profile:tiktok.com/user/xyz,
			// sc-domain:example.com, or https://example.com/ stay inside a
			// single path segment and cannot be misread as AIP-136 :method.
			return encodePathParam(s)
		}
		return placeholder // leave unresolved if not provided
	})

	// Build query string from remaining (non-path) args. The reserved BodyArgKey
	// never participates in the query string. Slice values ([]string, []any)
	// emit one ?k=v pair per element (repeat style — Google's REST APIs use
	// this for `fields`, `q`, label filters, etc., spec gum-fo59).
	// HeaderParams (binding) route specific args to HTTP headers instead of the
	// query string — e.g. fieldMask → X-Goog-FieldMask for Places (New)/Routes.
	headerParams := rv.Variant.Binding.HTTP.HeaderParams
	headerArgs := map[string]string{}
	queryVals := url.Values{}
	for k, v := range inv.Args {
		if pathParamNames[k] || k == BodyArgKey {
			continue
		}
		if hn, ok := headerParams[k]; ok {
			headerArgs[hn] = fmt.Sprintf("%v", v)
			continue
		}
		appendQueryValue(queryVals, k, v)
	}
	// auth_strategy=api_key: also pass the key as the universal ?key= query
	// param alongside the X-Goog-Api-Key header. Newer Google APIs read the
	// header; classic services (e.g. Maps geocoding/timezone) read only the
	// query param. Setting both is harmless — Google accepts either.
	if creds != nil && creds.APIKey != "" {
		queryVals.Set("key", creds.APIKey)
	}

	rawURL, err := t.resolveRequestURL(resolvedPath, creds != nil && (creds.Token != "" || creds.APIKey != "" || creds.QuotaProjectID != ""))
	if err != nil {
		return nil, err
	}
	if len(queryVals) > 0 {
		sep := "?"
		if strings.Contains(rawURL, "?") {
			sep = "&"
		}
		rawURL += sep + queryVals.Encode()
	}

	// Marshal the request body once if present and the method supports it.
	// Per HTTP semantics we only send bodies for POST/PUT/PATCH.
	upperMethod := strings.ToUpper(method)
	bodyBytes, bodyErr := marshalBody(inv.Args[BodyArgKey], upperMethod)
	if bodyErr != nil {
		return nil, fmt.Errorf("typedrestsdk: marshal request body: %w", bodyErr)
	}

	// doRequest performs a single HTTP attempt and returns the full response.
	doRequest := func() (body []byte, status int, headers http.Header, err error) {
		if ctx.Err() != nil {
			return nil, 0, nil, ctx.Err()
		}
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, reqErr := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if reqErr != nil {
			return nil, 0, nil, reqErr
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		// Binding-routed request headers (e.g. X-Goog-FieldMask). Set before auth
		// so an op can never clobber the Authorization/api-key headers below.
		for hn, hv := range headerArgs {
			req.Header.Set(hn, hv)
		}
		// §10.2 conditional request. The kernel holds a validator for this
		// exact (op_id, variant_id, args_canonical, auth_subject_fingerprint),
		// so upstream may answer 304 and spare the whole body. Set after the
		// binding-routed headers so an op cannot clobber the validator.
		if inv.IfNoneMatch != "" {
			req.Header.Set("If-None-Match", inv.IfNoneMatch)
		}
		if creds != nil && creds.Token != "" {
			req.Header.Set("Authorization", "Bearer "+creds.Token)
		}
		if creds != nil && creds.APIKey != "" {
			// Spec §7 auth_strategy=api_key: Google's universal API-key
			// header. The dispatcher guarantees Token is empty in this
			// branch (api_key vs Bearer are mutually exclusive on a single
			// request) but we set both fields independently so a future
			// adapter that needs to layer both can do so without changing
			// this code path.
			req.Header.Set("X-Goog-Api-Key", creds.APIKey)
		}
		if creds != nil && creds.QuotaProjectID != "" {
			// Google APIs that bill against user ADC need the quota project
			// attribution header. Setting this is harmless for APIs that
			// don't require it.
			req.Header.Set("X-Goog-User-Project", creds.QuotaProjectID)
		}
		resp, doErr := t.HTTPClient.Do(req)
		if doErr != nil {
			return nil, 0, nil, redactURLError(doErr)
		}
		defer func() { _ = resp.Body.Close() }()
		b, readErr := httputil.ReadCapped(resp.Body, t.MaxResponseBytes)
		return b, resp.StatusCode, resp.Header, readErr
	}

	// parseUpstreamError builds an UpstreamError from a non-2xx response.
	// headers may be nil; when present, Retry-After is parsed (status 429
	// or 503) and surfaced as RetryAfterMillis so the dispatch boundary can
	// attach retry_after_ms to the RATE_LIMITED envelope (spec §7).
	parseUpstreamError := func(status int, body []byte, headers http.Header) *UpstreamError {
		ue := &UpstreamError{
			HTTPStatus:   status,
			OpID:         inv.OpID,
			AuthStrategy: string(rv.Variant.AuthStrategy),
			rawBody:      append([]byte(nil), body...),
		}
		var eb googleErrorBody
		if jsonErr := json.Unmarshal(body, &eb); jsonErr == nil {
			ue.GoogleCode = eb.Error.Code.String()
			ue.GoogleStatus = eb.Error.Status
			ue.Message = eb.Error.Message
			violations := 0
			for _, detail := range eb.Error.Details {
				switch detail.Type {
				case "type.googleapis.com/google.rpc.RequestInfo":
					ue.RequestID = detail.RequestID
				case "type.googleapis.com/google.rpc.ErrorInfo":
					ue.ErrorReason = detail.Reason
					ue.ErrorDomain = detail.Domain
				case "type.googleapis.com/google.rpc.BadRequest":
					for _, v := range detail.FieldViolations {
						violations++
						if len(ue.Details) < 5 {
							ue.Details = append(ue.Details, fmt.Sprintf("%s: %s (%s)", v.Field, v.Description, v.Reason))
						}
					}
				}
			}
			if violations > len(ue.Details) {
				ue.Details = append(ue.Details, fmt.Sprintf("%d more field violations", violations-len(ue.Details)))
			}
			// Fall back to the legacy array only when no ErrorInfo detail
			// supplied a reason. An API that ships both keeps the typed one.
			if ue.ErrorReason == "" && len(eb.Error.Errors) > 0 {
				ue.ErrorReason = eb.Error.Errors[0].Reason
				ue.ErrorDomain = eb.Error.Errors[0].Domain
			}
		}
		if headers != nil {
			if secs := retryAfterSeconds(headers); secs > 0 {
				ue.RetryAfterMillis = int64(secs) * 1000
			}
		}
		return ue
	}

	// Retry loop for 5xx using cenkalti/backoff (max 3 retries).
	bo := backoff.WithContext(backoff.WithMaxRetries(backoff.NewExponentialBackOff(), 3), ctx)

	var finalBody []byte
	var finalStatus int
	var finalETag string
	var lastUpstreamErr *UpstreamError

	// accept keeps a response the caller returns. §10.2 makes 304 a success
	// rather than a client error: the body is empty on purpose and the kernel
	// serves the cached one, so it takes the same path as a 2xx instead of
	// falling through to the terminal 4xx arm.
	accept := func(body []byte, status int, headers http.Header) bool {
		if (status < 200 || status >= 300) && status != http.StatusNotModified {
			return false
		}
		finalBody = body
		finalStatus = status
		finalETag = headers.Get("ETag")
		return true
	}

	attemptError := func(err error) error {
		if ctx.Err() != nil {
			return backoff.Permanent(ctx.Err())
		}
		// Response-body cap breach is a permanent error — there's no
		// "retry smaller" semantic for an oversized upstream payload.
		// Surface as RESPONSE_TOO_LARGE so the dispatch boundary emits
		// the structured envelope (spec gum-4d66).
		if errors.Is(err, httputil.ErrResponseTooLarge) {
			return backoff.Permanent(dispatch.NewStructuredError(
				dispatch.ErrCodeResponseTooLarge,
				fmt.Sprintf("upstream response exceeded body cap for op %s", inv.OpID)).
				WithDetail("op_id", inv.OpID).
				WithDetail("cap_bytes", t.MaxResponseBytes).
				WithRetryable(false))
		}
		if !isIdempotentMethod(upperMethod) {
			return backoff.Permanent(err)
		}
		return err
	}

	operation := func() error {
		lastUpstreamErr = nil
		if ctx.Err() != nil {
			return backoff.Permanent(ctx.Err())
		}

		body, status, headers, err := doRequest()
		if err != nil {
			return attemptError(err)
		}

		if accept(body, status, headers) {
			return nil // success
		}

		if status == 429 {
			// Handle Retry-After: sleep then retry once more. SleepFn is
			// context-aware (default: timer + select on ctx) so a cancelled or
			// deadlined call returns immediately with no goroutine left sleeping
			// up to maxRetryAfterSeconds in the background (review gum-vcvt).
			if secs := retryAfterSeconds(headers); secs > 0 {
				if err := t.SleepFn(ctx, time.Duration(secs)*time.Second); err != nil {
					return backoff.Permanent(err)
				}
			}
			// Retry once more immediately within this attempt.
			body2, status2, headers2, err2 := doRequest()
			if err2 != nil {
				return attemptError(err2)
			}
			if accept(body2, status2, headers2) {
				return nil
			}
			// Still failing after retry — return as permanent 4xx-like (don't 5xx-retry 429).
			// Prefer headers2 (final attempt). Fall back to the first-attempt headers
			// when the second attempt didn't return a Retry-After hint.
			lastUpstreamErr = parseUpstreamError(status2, body2, headers2)
			if lastUpstreamErr.RetryAfterMillis == 0 && status2 == 429 {
				if secs := retryAfterSeconds(headers); secs > 0 {
					lastUpstreamErr.RetryAfterMillis = int64(secs) * 1000
				}
			}
			// A *5xx* after the Retry-After'd 429 is a transient server error, not a
			// terminal rate-limit: let the outer backoff loop retry it for idempotent
			// methods (mirrors the direct-5xx arm below). A repeat 429 — or any other
			// 4xx — is terminal here; we already honored its one Retry-After shot.
			if status2 >= 500 && isIdempotentMethod(upperMethod) {
				return lastUpstreamErr // retryable
			}
			return backoff.Permanent(lastUpstreamErr)
		}

		if status >= 500 {
			lastUpstreamErr = parseUpstreamError(status, body, headers)
			if !isIdempotentMethod(upperMethod) {
				// A 5xx on a non-idempotent method (POST/PATCH) may have already
				// taken effect server-side before the failure (e.g. Gmail accepted
				// the send, then the connection dropped). Retrying would duplicate
				// the write/send, so surface the error to the caller instead.
				return backoff.Permanent(lastUpstreamErr)
			}
			return lastUpstreamErr // retryable 5xx (idempotent method)
		}

		// 4xx (other): not retryable.
		lastUpstreamErr = parseUpstreamError(status, body, headers)
		return backoff.Permanent(lastUpstreamErr)
	}

	if err := backoff.Retry(operation, bo); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lastUpstreamErr != nil {
			return nil, lastUpstreamErr
		}
		return nil, err
	}

	return &dispatch.Response{
		Body:       finalBody,
		Format:     "json",
		StatusCode: finalStatus,
		ETag:       finalETag,
		BytesIn:    0,
		BytesOut:   len(finalBody),
	}, nil
}

// appendQueryValue adds key/v to vals under repeat style: slice values emit
// one ?key=elem pair per element rather than the Go default "[a b]" rendering.
// Scalars fall through to fmt.Sprintf("%v"). Spec gum-fo59.
func appendQueryValue(vals url.Values, key string, v any) {
	switch s := v.(type) {
	case nil:
		return
	case []string:
		for _, elem := range s {
			vals.Add(key, elem)
		}
	case []any:
		for _, elem := range s {
			vals.Add(key, formatQueryScalar(elem))
		}
	default:
		vals.Add(key, formatQueryScalar(v))
	}
}

// formatQueryScalar renders a scalar arg as a query-string value. JSON numbers
// arrive as float64; FormatFloat with the 'f' verb avoids scientific notation,
// so a large integer like 1500000000 stays "1500000000" instead of becoming
// "1.5e+09" (which Google REST APIs reject with 400). Non-float values keep the
// default formatting (int64, bool, string all render correctly).
func formatQueryScalar(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprintf("%v", v)
}

// isIdempotentMethod reports whether retrying a 5xx for this HTTP method is safe
// (no risk of a duplicate side effect). Per RFC 7231 §4.2.2 GET, HEAD, PUT,
// DELETE, OPTIONS, and TRACE are idempotent; POST and PATCH are not.
func isIdempotentMethod(m string) bool {
	switch m {
	case "GET", "HEAD", "PUT", "DELETE", "OPTIONS", "TRACE":
		return true
	}
	return false
}

// Accepted shapes:
//   - nil           → no body
//   - []byte        → sent verbatim
//   - string        → sent verbatim as UTF-8
//   - map/struct/…  → json.Marshal
func marshalBody(raw any, method string) ([]byte, error) {
	if raw == nil {
		return nil, nil
	}
	switch method {
	case "POST", "PUT", "PATCH":
		// continue
	default:
		return nil, nil
	}
	switch v := raw.(type) {
	case []byte:
		if len(v) == 0 {
			return nil, nil
		}
		return v, nil
	case string:
		if v == "" {
			return nil, nil
		}
		return []byte(v), nil
	default:
		return json.Marshal(v)
	}
}

// maxRetryAfterSeconds is the spec-mandated upper bound on Retry-After
// (gum-4pfi). A misbehaving upstream can otherwise wedge the executor for
// arbitrarily long; 5 minutes is the longest realistic backoff we honour
// inline before surfacing to the caller.
const maxRetryAfterSeconds = 300

// retryAfterSeconds parses the Retry-After header value in either form
// permitted by RFC 7231 §7.1.3: delta-seconds (e.g. "30") or HTTP-date
// (e.g. "Wed, 21 Oct 2015 07:28:00 GMT"). Past dates resolve to 0. All
// values are clamped to maxRetryAfterSeconds.
func retryAfterSeconds(h http.Header) int {
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if ra == "" {
		return 0
	}
	if n, err := strconv.Atoi(ra); err == nil {
		return clampRetryAfter(n)
	}
	if t, err := http.ParseTime(ra); err == nil {
		delta := int(time.Until(t).Seconds())
		if delta < 0 {
			return 0
		}
		return clampRetryAfter(delta)
	}
	return 0
}

func clampRetryAfter(n int) int {
	if n < 0 {
		return 0
	}
	if n > maxRetryAfterSeconds {
		return maxRetryAfterSeconds
	}
	return n
}
