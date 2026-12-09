// Package mcp is the thin MCP server presentation layer (spec.md §14).
//
// Registers meta-tools and convenience tools against a dispatch.Dispatcher.
// Presentation layers stay thin; internal/dispatch owns the invocation lifecycle.
package mcp

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ehmo/gum/internal/catalog"
	"github.com/ehmo/gum/internal/dispatch"
	"github.com/ehmo/gum/internal/embed"
	"github.com/ehmo/gum/internal/embedded"
	"github.com/ehmo/gum/internal/lro"
	"github.com/ehmo/gum/internal/output/profile"
	profilepkg "github.com/ehmo/gum/internal/profile"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// listPageCap is the server-chosen page cap for MCP list methods
// (resources/list, resources/templates/list, tools/list, prompts/list).
// Spec §13: "GUM uses a server-chosen page cap of 100 entries; there is no
// client page-size input in the MCP 2025-11-25 contract".
const listPageCap = 100

// metaToolNames is the canonical ordered list of Tier A meta-tools.
var metaToolNames = []string{
	"gum.search_apis",
	"gum.describe_op",
	"gum.read",
	"gum.write",
	"gum.destructive",
	"gum.code",
	"gum.poll",
	"gum.cache_stats",
	"gum.gain",
}

// lroPoller is the minimal interface the handler depends on. *lro.Poller
// satisfies it; tests inject fakes.
type lroPoller interface {
	Poll(ctx context.Context, operationName string) (any, error)
}

// pollerFactory constructs a Poller for one handlePoll invocation. The factory
// pattern lets handlePoll inject an OnTick callback that knows the request-
// specific progress token. Tests substitute fakes by overriding this field.
type pollerFactory func(onTick func(elapsed time.Duration)) lroPoller

// sdkServer wraps *sdkmcp.Server to provide a 2-argument Connect method
// (ctx, transport) so test helpers can obtain a *ServerSession handle without
// supplying ServerSessionOptions. The embedded *sdkmcp.Server promotes AddTool
// and Run so all existing call-sites remain unchanged.
type sdkServer struct {
	*sdkmcp.Server
}

// Connect delegates to the underlying Server with nil options.
func (w *sdkServer) Connect(ctx context.Context, t sdkmcp.Transport) (*sdkmcp.ServerSession, error) {
	return w.Server.Connect(ctx, t, nil)
}

// Server wraps the go-sdk MCP server and registers all 27 Tier A tools
// before accepting connections. All tool registrations MUST happen before
// Run is called (spec.md §4.2).
type Server struct {
	disp                  dispatch.Dispatcher
	snapshot              *catalog.Catalog
	opByID                map[string]*catalog.Op
	bm25                  *embed.Index
	bm25Once              sync.Once // guards the lazy bm25 build (goroutine-per-session)
	bm25Err               error
	sdkSrv                *sdkServer
	convenienceToolNames  []string
	pollerFactory         pollerFactory   // injectable; nil → default production poller
	profile               profilepkg.Name // active profile; resolves <data home>/gum/<profile>/audit.broken
	healthCache           healthSnapshotCache
	roots                 rootsCache   // per-session roots/list cache (§9.2)
	logger                *slog.Logger // §14.1 rule 2 injected logger; nil means slog.Default()
	suppressLossyWarnings bool         // --no-warn-lossy; silences the §9.2 shadowing warning
}

// SetLogger injects the logger this package emits through (spec §14.1 rule
// 2). Passing nil restores the slog.Default() fallback. Callers inject
// before Run; the field is not guarded, because the SDK server is
// single-threaded until Run starts.
func (s *Server) SetLogger(l *slog.Logger) {
	s.logger = l
}

// log returns the injected logger, or slog.Default() when none was wired.
func (s *Server) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// SetProfile sets the active profile used for per-profile filesystem paths
// (currently only audit.broken sentinel resolution in handleCacheStats).
// An empty value resets to the "default" profile.
func (s *Server) SetProfile(name string) error {
	profileName, err := profilepkg.Parse(name)
	if err != nil {
		return err
	}
	s.profile = profileName
	return nil
}

// defaultPollerFactory constructs an *lro.Poller wired to the §5.7 routing
// table (internal/lro/routing) plus the two GET fallback templates. The
// LastHost field stays empty: fallback steps 2/3 activate only
// once dispatch starts threading the per-session last-upstream-host into the
// factory (a follow-up §5.7 wiring task). With LastHost empty, the fetcher
// still serves operation names that hit a routing-table entry (Compute,
// Cloud Run, google.longrunning.Operations) and surfaces ErrUnroutable for
// everything else, matching the documented LRO behaviour without
// the previous "all calls fail" stub.
func (s *Server) defaultPollerFactory(onTick func(elapsed time.Duration)) lroPoller {
	return &lro.Poller{
		Fetcher: &lro.HTTPFetcher{},
		OnTick:  onTick,
	}
}

// Version is the advertised server version. Wired from main.version at process
// boot via SetVersion; defaults to "0.1.0-dev" for tests.
var Version = "0.1.0-dev"

// SetVersion overrides the package-level Version. Callers must invoke before
// NewServer.
func SetVersion(v string) {
	if v != "" {
		Version = v
	}
}

// NewServer constructs a Server wrapping disp. The catalog is loaded from
// the embedded snapshot, so all 27 tools are registered with real handlers
// that can route through the dispatcher.
func NewServer(disp dispatch.Dispatcher) *Server {
	return NewServerWithCatalog(disp, defaultCatalog())
}

// NewServerWithCatalog lets callers (tests, alternate entry points) inject
// a specific catalog snapshot instead of the embedded one.
func NewServerWithCatalog(disp dispatch.Dispatcher, snapshot *catalog.Catalog) *Server {
	var opByID map[string]*catalog.Op
	if snapshot != nil {
		opByID = make(map[string]*catalog.Op, len(snapshot.Ops))
		for i := range snapshot.Ops {
			opByID[snapshot.Ops[i].OpID] = &snapshot.Ops[i]
		}
	}
	s := &Server{
		disp:     disp,
		snapshot: snapshot,
		opByID:   opByID,
		profile:  "default",
	}
	sdkSrv := &sdkServer{sdkmcp.NewServer(
		&sdkmcp.Implementation{Name: "gum", Version: Version},
		&sdkmcp.ServerOptions{
			Capabilities: &sdkmcp.ServerCapabilities{
				// ListChanged stays false: spec §4.1 forbids
				// tools/list_changed and dynamic Tier B materialization. The
				// invariant is enforced by TestMCPNoSpuriousListChangedNotifications.
				Tools:       &sdkmcp.ToolCapabilities{ListChanged: false},
				Resources:   &sdkmcp.ResourceCapabilities{ListChanged: false},
				Prompts:     &sdkmcp.PromptCapabilities{ListChanged: false},
				Completions: &sdkmcp.CompletionCapabilities{},
			},
			CompletionHandler: s.handleComplete,
			// Spec §13 fixes the list page cap at 100 entries. The SDK
			// default is 1000, so leaving this unset would hand clients pages
			// the spec does not permit.
			PageSize: listPageCap,
		},
	)}
	s.sdkSrv = sdkSrv

	// metaAnnotations is the centralized annotation map (spec.md §13); each
	// meta-tool that carries static MCP annotations is listed there.
	metaAnnotations := TierAMetaToolAnnotations()
	for _, name := range metaToolNames {
		toolName := name
		tool := setOutputSchema(&sdkmcp.Tool{
			Name:        toolName,
			Description: metaToolDescription(toolName),
			InputSchema: metaToolSchema(toolName),
			Annotations: metaAnnotations[toolName],
			Meta:        promptCacheHintMeta(),
		}, metaToolOutputSchema(toolName))
		sdkSrv.AddTool(tool, s.makeMetaToolHandler(toolName))
	}
	s.registerSkillTools()

	s.registerConvenienceTools(embedded.TierARosterJSON)
	s.registerResultsResource()
	s.registerHelpResources()
	s.registerStaticResources()
	s.registerResourceTemplates()
	s.registerPrompts()

	// Spec §13.2 pins the contract to MCP 2025-11-25. The floor also closes
	// legacy JSON-RPC batching, which the pinned transport still accepts on a
	// pre-2025-06-18 session with no size cap of any kind.
	s.sdkSrv.AddReceivingMiddleware(rejectLegacyProtocol)

	return s
}

// setOutputSchema assigns an output schema only when there is one to assign.
//
// sdkmcp.Tool.OutputSchema is `any` with `omitempty`. Assigning a nil
// json.RawMessage to it yields a non-nil interface holding a nil slice, so
// omitempty never fires and the tool ships `"outputSchema":null`. MCP allows
// the key to be absent but requires a schema object when it is present, so a
// strict client rejects the entire tools/list response over one such tool
// (bead gum-tq5v). Guarded by TestToolsListNeverPutsNullOutputSchemaOnTheWire.
func setOutputSchema(tool *sdkmcp.Tool, schema json.RawMessage) *sdkmcp.Tool {
	if len(schema) > 0 {
		tool.OutputSchema = schema
	}
	return tool
}

func (s *Server) registerSkillTools() {
	annotations := &sdkmcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: boolPtr(false),
	}
	for _, def := range []struct {
		name         string
		description  string
		schema       json.RawMessage
		outputSchema json.RawMessage
		handler      sdkmcp.ToolHandler
	}{
		{
			name:         "skills_list",
			description:  "List embedded gum agent skills without returning skill bodies.",
			schema:       skillsListSchema(),
			outputSchema: skillsListResultSchema(),
			handler:      s.handleSkillsList,
		},
		{
			// skills_get registers no outputSchema on purpose. Its payload is
			// one skill body, and structuredContent would put that body on the
			// wire a second time beside the text content. The skill helpers sit
			// outside the Tier A roster (§4.2, §13), so no spec rule requires
			// a schema here, and MCP does not require one.
			name:        "skills_get",
			description: "Return one embedded gum agent skill body.",
			schema:      skillsGetSchema(),
			handler:     s.handleSkillsGet,
		},
	} {
		toolDef := def
		s.sdkSrv.AddTool(setOutputSchema(&sdkmcp.Tool{
			Name:        toolDef.name,
			Description: toolDef.description,
			InputSchema: toolDef.schema,
			Annotations: annotations,
			Meta:        promptCacheHintMeta(),
		}, toolDef.outputSchema), validatedHandler(toolDef.name, toolDef.schema, toolDef.handler))
	}
}

// defaultCatalog returns the embedded catalog snapshot, or nil if the embedded
// JSON cannot be parsed.
func defaultCatalog() *catalog.Catalog {
	if len(embedded.CatalogJSON) == 0 {
		return nil
	}
	var c catalog.Catalog
	if err := json.Unmarshal(embedded.CatalogJSON, &c); err != nil {
		return nil
	}
	return &c
}

// rosterJSON is the minimal shape of data/tier-a-roster.v1.json.
type rosterJSON struct {
	ConvenienceTools []string `json:"convenience_tools"`
}

// registerConvenienceTools parses rosterData and registers each convenience
// tool name with a real handler that routes through the catalog.
func (s *Server) registerConvenienceTools(rosterData []byte) {
	if len(rosterData) == 0 {
		return
	}
	var roster rosterJSON
	if err := json.Unmarshal(rosterData, &roster); err != nil {
		return
	}
	// Apply the same §13 read/destructive hints the meta tools get. Without this
	// every convenience tool registered with nil Annotations, and the SDK
	// serializes a nil DestructiveHint as destructiveHint=true on the wire — so
	// write tools like gmail_send were advertised to clients as destructive.
	annotations := TierAMetaToolAnnotations()
	for _, name := range roster.ConvenienceTools {
		toolName := name
		s.sdkSrv.AddTool(
			setOutputSchema(&sdkmcp.Tool{
				Name:        toolName,
				Description: convenienceToolDescription(toolName),
				InputSchema: convenienceToolSchema(toolName),
				Annotations: annotations[toolName],
				Meta:        promptCacheHintMeta(),
			}, convenienceToolOutputSchema(toolName)),
			s.makeConvenienceHandler(toolName),
		)
		s.convenienceToolNames = append(s.convenienceToolNames, name)
	}
}

// stringArg extracts a string value from args by key, returning "" if absent or not a string.
func stringArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

// maxItemsOverride maps the meta-tool max_items arg onto the output profile's
// per-invocation cap. An absent arg leaves the active profile's own cap in
// force. Returns ok=false for a value the schema would have rejected, so a
// client that ignores the schema gets INVALID_ARGS instead of silent shaping.
//
// The arg exists because a profile cap sized for an LLM context window is the
// wrong bound on a batch the caller already sized: a 245-keyword request capped
// at 100 could return every result only via format "raw", which carries no
// adapter annotations (gum-pmbp).
func maxItemsOverride(v any) (profile.MaxItemsOverride, bool) {
	if v == nil {
		return profile.MaxItemsOverride{}, true
	}
	if s, isStr := v.(string); isStr {
		if strings.EqualFold(strings.TrimSpace(s), "all") {
			return profile.MaxItemsOverride{Mode: profile.MaxItemsUnlimited}, true
		}
		return profile.MaxItemsOverride{}, false
	}

	n, isNum := numericArg(v)
	if !isNum || n < 1 || n != math.Trunc(n) {
		return profile.MaxItemsOverride{}, false
	}

	return profile.MaxItemsOverride{Mode: profile.MaxItemsLimit, Value: int(n)}, true
}

// numericArg coerces a JSON-decoded value to float64. JSON numbers decode to
// float64, but a programmatic caller may pass int/int64/json.Number, so handle
// those too. Returns (0, false) for non-numeric values.
func numericArg(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// Run starts the MCP server on the given transport and blocks until the
// client disconnects or ctx is cancelled.
func (s *Server) Run(ctx context.Context, transport sdkmcp.Transport) error {
	return s.sdkSrv.Run(ctx, transport)
}

// MetaToolNames returns the 9 meta-tool names registered on this server.
func (s *Server) MetaToolNames() []string {
	names := make([]string, len(metaToolNames))
	copy(names, metaToolNames)
	return names
}

// ConvenienceToolNames returns the convenience tool names registered.
func (s *Server) ConvenienceToolNames() []string {
	if s.convenienceToolNames == nil {
		return []string{}
	}
	names := make([]string, len(s.convenienceToolNames))
	copy(names, s.convenienceToolNames)
	return names
}

// AllToolNames returns all tool names (meta + convenience).
func (s *Server) AllToolNames() []string {
	all := s.MetaToolNames()
	all = append(all, s.ConvenienceToolNames()...)
	return all
}

// Sessions returns the underlying SDK server's active sessions. Exposed so
// tests can drive session-scoped helpers (e.g. ResolveProjectRootForRequest)
// after a client has connected over an in-memory transport.
func (s *Server) Sessions() iter.Seq[*sdkmcp.ServerSession] {
	return s.sdkSrv.Sessions()
}
