package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/ehmo/gum/internal/embedded"
	"github.com/ehmo/gum/internal/help/topics"
	"github.com/ehmo/gum/internal/output/jcs"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	helpTopicsURI      = "gum://help/topics"
	helpTopicTemplate  = "gum://help/{topic}"
	helpTopicURIPrefix = "gum://help/"
)

// jsonRPCResourceNotFnd is the JSON-RPC error.code gum emits on
// RESOURCE_NOT_FOUND. It is the code the SDK itself emits for a missing
// resource, so gum-produced and SDK-produced not-found errors carry one code
// on the wire and a client needs one branch. SEP-2164 folded resource
// not-found into Invalid Params (-32602) at go-sdk v1.7.0; v1.6.x used -32002.
// The SDK's own mcp.CodeResourceNotFound alias is deprecated in favour of
// jsonrpc.CodeInvalidParams, which is what this tracks.
//
// Spec §13 specifies -32004, which gum cannot emit: the SDK reserves
// -32004 for jsonrpc2.ErrServerClosing and turns any -32004 handler reply into
// a connection close on the client. The application-level envelope still
// carries "error_code": "RESOURCE_NOT_FOUND", so §13's "assert both the
// JSON-RPC error code and the error.data.error_code" requirement is satisfied
// at the envelope level.
const jsonRPCResourceNotFnd = jsonrpc.CodeInvalidParams

// helpTopicRow mirrors one row in internal/embedded/data/help-topics.v1.json (embedded as
// HelpTopicsJSON). Re-declared locally so the package boundary remains
// dispatch-free.
type helpTopicRow struct {
	Topic              string `json:"topic"`
	Status             string `json:"status"`
	OneLineDescription string `json:"one_line_description"`
	RedirectTopic      string `json:"redirect_topic"`
}

// helpTopicsManifest is the embedded seed-set wrapper. schema_version is
// reserved for a future ABI gate and ignored.
type helpTopicsManifest struct {
	SchemaVersion int            `json:"schema_version"`
	Topics        []helpTopicRow `json:"topics"`
}

// validateHelpTopicSizes is the 8 KiB ceiling check registerHelpResources
// runs at startup. It is a variable so a test can install a failing check and
// reach the panic; the embedded filesystem it walks cannot be swapped from
// this package, and every shipped topic fits (bead gum-p1ko).
var validateHelpTopicSizes = topics.ValidateSizes

// registerHelpResources wires gum://help/topics (fixed URI, TOON body) and
// gum://help/{topic} (parameterised, markdown body) per spec §13.
func (s *Server) registerHelpResources() {
	// Build-time fail-safe: surface HELP_TOPIC_TOO_LARGE before any client
	// hits a truncated topic. Defensive — the same check runs in tests.
	if err := validateHelpTopicSizes(); err != nil {
		panic(fmt.Sprintf("mcp: %v", err))
	}
	s.sdkSrv.AddResource(
		&sdkmcp.Resource{
			Name:        "gum_help_topics",
			Title:       "GUM help topics",
			Description: "TOON-rows enumeration of every help topic served by gum://help/{topic}.",
			URI:         helpTopicsURI,
			MIMEType:    "text/plain",
		},
		s.handleHelpTopicsList,
	)
	s.sdkSrv.AddResourceTemplate(
		&sdkmcp.ResourceTemplate{
			Name:        "gum_help_topic",
			Title:       "GUM help topic",
			Description: "Per-topic markdown help body. Topic identifier is the kebab-case slug listed by gum://help/topics.",
			URITemplate: helpTopicTemplate,
			MIMEType:    "text/markdown",
		},
		s.handleHelpTopicRead,
	)
}

// handleHelpTopicsList is the resources/read handler for the fixed
// gum://help/topics URI. It serialises the embedded manifest as a TOON
// document sorted lexicographically by topic identifier.
func (s *Server) handleHelpTopicsList(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
	manifest, err := loadHelpManifest()
	if err != nil {
		return nil, resourceNotFoundError(req.Params.URI, "help topics manifest unavailable")
	}
	body := renderHelpTopicsTOON(manifest.Topics)
	return &sdkmcp.ReadResourceResult{
		Contents: []*sdkmcp.ResourceContents{
			{URI: req.Params.URI, MIMEType: "text/plain", Text: body},
		},
	}, nil
}

// handleHelpTopicRead is the resources/read handler for the parameterised
// gum://help/{topic} URI. Active topics return their embedded markdown body;
// deprecated topics return the §7 JSON-valued redirect shape; unknown topics
// produce the canonical RESOURCE_NOT_FOUND envelope (spec §13).
func (s *Server) handleHelpTopicRead(_ context.Context, req *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
	uri := req.Params.URI
	name, ok := parseHelpTopicURI(uri)
	if !ok {
		return nil, resourceNotFoundError(uri, "")
	}
	manifest, err := loadHelpManifest()
	if err != nil {
		return nil, resourceNotFoundError(uri, name)
	}
	row, found := findTopicRow(manifest.Topics, name)
	if !found {
		return nil, resourceNotFoundError(uri, name)
	}
	if row.Status == "deprecated" {
		// jcs.Marshal, not json.Marshal: spec §13 requires a
		// JCS-canonical body and encoding/json HTML-escapes '&', '<' and '>',
		// which RFC 8785 forbids. The error is discarded for the same reason
		// json.Marshal's was: the payload is two strings, so neither encoder
		// has a failure mode to report (bead gum-yi62).
		payload, _ := jcs.Marshal(map[string]any{
			"status":   "deprecated",
			"redirect": row.RedirectTopic,
		})
		return &sdkmcp.ReadResourceResult{
			Contents: []*sdkmcp.ResourceContents{
				{URI: uri, MIMEType: "application/json", Text: string(payload)},
			},
		}, nil
	}
	body, ok := topics.Read(name)
	if !ok {
		// Manifest says the topic exists but no markdown ships. The build-time
		// test catches this drift; at runtime we still return a clear error.
		return nil, resourceNotFoundError(uri, name)
	}
	return &sdkmcp.ReadResourceResult{
		Contents: []*sdkmcp.ResourceContents{
			{URI: uri, MIMEType: "text/markdown", Text: string(body)},
		},
	}, nil
}

var (
	helpManifestMu   sync.RWMutex
	helpManifestPtr  *byte
	helpManifestLen  int
	helpManifestData *helpTopicsManifest
)

func loadHelpManifest() (*helpTopicsManifest, error) {
	raw := embedded.HelpTopicsJSON
	var ptr *byte
	if len(raw) > 0 {
		ptr = &raw[0]
	}
	helpManifestMu.RLock()
	if helpManifestData != nil && helpManifestPtr == ptr && helpManifestLen == len(raw) {
		m := helpManifestData
		helpManifestMu.RUnlock()
		return m, nil
	}
	helpManifestMu.RUnlock()

	var m helpTopicsManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	helpManifestMu.Lock()
	helpManifestPtr = ptr
	helpManifestLen = len(raw)
	helpManifestData = &m
	helpManifestMu.Unlock()
	return &m, nil
}

func findTopicRow(rows []helpTopicRow, name string) (helpTopicRow, bool) {
	for _, r := range rows {
		if r.Topic == name {
			return r, true
		}
	}
	return helpTopicRow{}, false
}

// parseHelpTopicURI accepts `gum://help/<topic>` and returns the topic slug.
// Rejects gum://help/topics (reserved for the list resource), embedded
// slashes/queries/fragments, and non-kebab-lowercase identifiers.
func parseHelpTopicURI(uri string) (string, bool) {
	if !strings.HasPrefix(uri, helpTopicURIPrefix) {
		return "", false
	}
	tail := strings.TrimPrefix(uri, helpTopicURIPrefix)
	if tail == "" || tail == "topics" {
		return "", false
	}
	if strings.ContainsAny(tail, "/?#") {
		return "", false
	}
	for _, c := range tail {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '-':
		default:
			return "", false
		}
	}
	return tail, true
}

// renderHelpTopicsTOON serialises the manifest as a TOON document. The
// header carries the synthetic op/variant identifiers chosen so the body
// passes the in-tree TOON validator without re-using any real op_id.
func renderHelpTopicsTOON(rows []helpTopicRow) string {
	sorted := append([]helpTopicRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Topic < sorted[j].Topic })

	var b strings.Builder
	b.WriteString("op: gum.help.topics\n")
	b.WriteString("variant: gum.help.topics.v1\n")
	b.WriteString("format_version: 1\n")
	b.WriteString("fields: topic,status,one_line_description,redirect_topic\n")
	fmt.Fprintf(&b, "count: %d\n", len(sorted))
	b.WriteString("\n")
	for _, r := range sorted {
		b.WriteString(csvField(r.Topic))
		b.WriteByte(',')
		b.WriteString(csvField(r.Status))
		b.WriteByte(',')
		b.WriteString(csvField(r.OneLineDescription))
		b.WriteByte(',')
		b.WriteString(csvField(r.RedirectTopic))
		b.WriteByte('\n')
	}
	return b.String()
}

// csvField applies the spec §9.0 TOON quoting rule: bare unless the value
// contains a comma, double quote, or newline; otherwise wrapped in double
// quotes with internal `"` escaped as `""`.
func csvField(s string) string {
	if s == "" {
		return ""
	}
	if !strings.ContainsAny(s, ",\"\n") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// resourceNotFoundError builds the spec §13 RESOURCE_NOT_FOUND
// envelope wrapped in JSON-RPC (-32004). The envelope is the same for both
// gum://help/topics-list failure and gum://help/<unknown> not-found.
func resourceNotFoundError(uri, topic string) *jsonrpc.Error {
	envelope := map[string]any{
		"error_code":   "RESOURCE_NOT_FOUND",
		"uri":          uri,
		"user_message": fmt.Sprintf("Resource not found: %s.", uri),
		"suggestion":   "Call resources/read on gum://help/topics for valid help topics when the URI starts with gum://help/.",
	}
	if topic != "" {
		envelope["topic"] = topic
	}
	data, _ := json.Marshal(envelope)
	return &jsonrpc.Error{
		Code:    jsonRPCResourceNotFnd,
		Message: "Resource not found",
		Data:    data,
	}
}
