package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/ehmo/gum/internal/catalog"
	"github.com/ehmo/gum/internal/dispatch"
	"github.com/ehmo/gum/internal/embed"
	"github.com/ehmo/gum/internal/mcp"
	outprofile "github.com/ehmo/gum/internal/output/profile"
	"github.com/spf13/cobra"
)

// newMetaToolDispatcher is the dispatcher constructor used by the meta-tool
// commands (read/write/destructive/code). It is a package var so tests can
// inject a fake dispatcher without a live profile, mirroring the
// newCallDispatcher seam used by `gum call` (jit_auth.go).
var newMetaToolDispatcher = newDefaultDispatcherForProfile

// newCodeToolDispatcher avoids eager profile-scope keyring reads for the
// no-auth top-level gum.code op. It remains injectable for CLI tests.
var newCodeToolDispatcher = newDefaultCodeDispatcherForProfile

// codeStdinIsTTY decides whether `gum code` may prompt for the spec §6.1
// confirmation. It is a package var so tests can drive the interactive arm
// without a PTY, mirroring the dispatcher seams above.
var codeStdinIsTTY = isReaderTerminal

// parseArgsJSON unmarshals a --args=JSON flag into a map. Empty string yields
// an empty map. Uses json.Number to preserve >53-bit integer IDs and rejects
// JSON null.
func parseArgsJSON(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("--args must be a JSON object: %w", err)
	}
	if out == nil {
		return nil, fmt.Errorf("--args must be a JSON object, not null")
	}
	return out, nil
}

// dispatchToWriter dispatches inv (under the named profile) and writes the
// shaped body to w with a trailing newline. Dispatch errors are rendered to
// errW (stderr) so stdout stays clean for pipelines; the returned error is the
// already-rendered sentinel so cobra/main don't double-print.
func dispatchToWriter(ctx context.Context, profile string, w, errW io.Writer, inv *dispatch.Invocation) error {
	return dispatchToWriterWithRisk(ctx, profile, w, errW, inv, "")
}

func dispatchToWriterWithRisk(ctx context.Context, profile string, w, errW io.Writer, inv *dispatch.Invocation, requestedRisk string) error {
	return dispatchToWriterWithFactory(ctx, profile, w, errW, inv, requestedRisk, newMetaToolDispatcher)
}

func dispatchToWriterWithFactory(ctx context.Context, profile string, w, errW io.Writer, inv *dispatch.Invocation, requestedRisk string, factory func(string) dispatch.Dispatcher) error {
	disp := factory(profile)
	shaped, err := disp.Dispatch(ctx, inv)
	if err != nil {
		return printDispatchError(errW, requestedRisk, err)
	}
	// Mirror gum call: if shaping yielded no body bytes but structured content is
	// present, emit the structured content rather than a bare newline.
	if len(shaped.Body) == 0 && shaped.StructuredContent != nil {
		b, merr := json.Marshal(shaped.StructuredContent)
		if merr != nil {
			return merr
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(w)
		printShapingNotice(errW, shaped)
		return nil
	}
	if _, err := w.Write(shaped.Body); err != nil {
		return err
	}
	if len(shaped.Body) == 0 || shaped.Body[len(shaped.Body)-1] != '\n' {
		_, _ = fmt.Fprintln(w)
	}
	printShapingNotice(errW, shaped)
	return nil
}

// printShapingNotice writes the shaping notice for shaped to errW: the profile's
// on_empty message, the fields it dropped, and the rows it collapsed. It goes to
// stderr so stdout stays a clean machine-readable body for pipelines (spec §12),
// and it is a no-op when the profile changed nothing.
func printShapingNotice(errW io.Writer, shaped *dispatch.ShapedResponse) {
	printShapingNoticeWithHint(errW, shaped, "--format raw")
}

func printShapingNoticeWithHint(errW io.Writer, shaped *dispatch.ShapedResponse, rawHint string) {
	if errW == nil || shaped == nil {
		return
	}
	msg := outprofile.ShapingNotice(outprofile.NoticeInput{
		DroppedPaths:    shaped.DroppedPaths,
		CollapsedArrays: shaped.CollapsedArrays,
		DedupedRows:     shaped.DedupedRows,
		LimitedRows:     shaped.LimitedRows,
		RawHint:         rawHint,
		AnnotationPaths: shaped.AnnotationPaths,
		MaxItemsHint:    "--max-items all",
		FullResultPath:  shaped.FullResultPath,
		OnEmptyMessage:  onEmptyMessageOf(shaped),
	})
	if msg != "" {
		_, _ = fmt.Fprintln(errW, msg)
	}
}

// onEmptyMessageOf returns the profile's on_empty string from the §13 envelope,
// or "" when shaping left records behind. The message lives in the envelope
// rather than in the body (§9.1 rule 2), so stdout keeps a parseable payload
// and the operator still learns why it is empty.
func onEmptyMessageOf(shaped *dispatch.ShapedResponse) string {
	if shaped == nil || shaped.Expression == nil || shaped.Expression.OnEmptyMessage == nil {
		return ""
	}
	return *shaped.Expression.OnEmptyMessage
}

// dispatchAndRender dispatches inv and renders the result in format. CLI-only
// human formats (table/csv/markdown/value) are rendered here from the structured
// result (dispatch runs json under the hood); the kernel's wire formats
// (raw/toon/json, or empty for the default) pass straight through. Shared by the
// meta-tool commands (read/write/destructive) so their --output matches gum call.
func dispatchAndRender(cmd *cobra.Command, inv *dispatch.Invocation, requestedRisk, format string) error {
	out := cmd.OutOrStdout()
	profile := resolveProfileFlag(cmd)
	if cliFormatNeedsStructured(format) {
		inv.Format = "json"
		shaped, err := newMetaToolDispatcher(profile).Dispatch(cmd.Context(), inv)
		if err != nil {
			return printDispatchError(cmd.ErrOrStderr(), requestedRisk, err)
		}
		v := shaped.StructuredContent
		if v == nil && len(shaped.Body) > 0 {
			if jerr := json.Unmarshal(shaped.Body, &v); jerr != nil {
				return fmt.Errorf("render %s output: upstream response is not JSON (use --output json or --format raw): %w", format, jerr)
			}
		}
		// table/csv/markdown/value render from StructuredContent, which is the
		// shaped tree, so these formats hide exactly what the wire formats hide
		// and need the same notice.
		if rerr := renderStructured(out, format, v); rerr != nil {
			return rerr
		}
		printShapingNotice(cmd.ErrOrStderr(), shaped)
		return nil
	}
	inv.Format = format
	return dispatchToWriterWithRisk(cmd.Context(), profile, out, cmd.ErrOrStderr(), inv, requestedRisk)
}

// metaToolFormat resolves the output format for a meta-tool command: an
// explicit --output (any CLI format) wins, else the legacy --format
// (toon|json|raw), else the GUM_DEFAULT_OUTPUT personal default (matching gum
// call), else empty (kernel default = TOON). Unlike gum call there is no
// TTY-aware table default, since these commands mirror the agent-facing
// gum.read/write/destructive tools.
func metaToolFormat(output, format string) (string, error) {
	if strings.TrimSpace(output) != "" {
		f := normalizeFormat(output)
		if !validCLIFormat(f) {
			return "", cliArgInvalid(fmt.Sprintf("unknown --output %q: want table|json|toon|csv|markdown|raw|value(<path>)", f))
		}
		return f, nil
	}
	if f := strings.TrimSpace(format); f != "" {
		// --format is the legacy kernel-format selector; validate locally so a
		// typo yields a clean usage error rather than a dispatch error blob.
		switch f {
		case "toon", "json", "raw":
			return f, nil
		default:
			return "", cliArgInvalid(fmt.Sprintf("unknown --format %q: want toon|json|raw", f))
		}
	}
	// No explicit selector: honour the operator's personal default, matching
	// gum call so GUM_DEFAULT_OUTPUT is not a partial preference. An invalid
	// value is ignored (falls through to the kernel default), never fatal.
	if env := strings.TrimSpace(os.Getenv("GUM_DEFAULT_OUTPUT")); env != "" {
		if f := normalizeFormat(env); validCLIFormat(f) {
			return f, nil
		}
	}
	return "", nil
}

// maxItemsUsage is the shared --max-items help text.
const maxItemsUsage = `Result cap for this call: a positive integer, or "all" for every result (default: the profile's cap)`

// registerMaxItemsFlag adds --max-items to cmd, binding it to raw.
func registerMaxItemsFlag(cmd *cobra.Command, raw *string) {
	cmd.Flags().StringVar(raw, "max-items", "", maxItemsUsage)
}

// parseMaxItems maps the --max-items flag onto the profile's per-invocation
// override. An empty string leaves the active profile's own cap in force.
//
// The flag exists because a profile cap that protects an LLM context window is
// the wrong bound on a batch the caller already sized: a 245-keyword request
// capped at 100 could return every result only via --format raw, which carries
// no adapter annotations (gum-pmbp).
func parseMaxItems(raw string) (outprofile.MaxItemsOverride, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return outprofile.MaxItemsOverride{}, nil
	}
	if strings.EqualFold(trimmed, "all") {
		return outprofile.MaxItemsOverride{Mode: outprofile.MaxItemsUnlimited}, nil
	}

	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 1 {
		return outprofile.MaxItemsOverride{}, cliArgInvalid(
			fmt.Sprintf("--max-items takes a positive integer or \"all\", got %q", raw))
	}

	return outprofile.MaxItemsOverride{Mode: outprofile.MaxItemsLimit, Value: n}, nil
}

// newReadCmd implements `gum read <op_id> [--args=JSON] [--format=...]`.
func newReadCmd() *cobra.Command {
	var (
		argsJSON string
		format   string
		output   string
		maxItems string
	)
	cmd := &cobra.Command{
		Use:   "read <op_id>",
		Short: "Invoke a read-class catalog op",
		Example: "  # List the 5 most recent Gmail messages\n" +
			"  gum read gmail.users.messages.list --args '{\"userId\":\"me\",\"maxResults\":5}'\n" +
			"  # Pipe machine-readable JSON to jq\n" +
			"  gum read calendar.events.list --args '{\"calendarId\":\"primary\"}' | jq '.items[].summary'",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeOpIDByRisk("read"),
		RunE: func(cmd *cobra.Command, args []string) error {
			parsed, err := parseArgsJSON(argsJSON)
			if err != nil {
				return err
			}
			fmtSel, ferr := metaToolFormat(output, format)
			if ferr != nil {
				return ferr
			}
			itemCap, cerr := parseMaxItems(maxItems)
			if cerr != nil {
				return cerr
			}
			inv := &dispatch.Invocation{
				OpID:     args[0],
				Args:     parsed,
				Caller:   dispatch.CallerCLI,
				MaxItems: itemCap,
			}
			return dispatchAndRender(cmd, inv, "read", fmtSel)
		},
	}
	cmd.Flags().StringVar(&argsJSON, "args", "", "JSON object of op arguments")
	cmd.Flags().StringVar(&format, "format", "", "Output format (toon|json|raw)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Human output format: table|json|toon|csv|markdown|raw|value(<path>) (default: kernel TOON)")
	registerMaxItemsFlag(cmd, &maxItems)
	return cmd
}

// newWriteCmd implements `gum write <op_id> [--args=JSON] [--allow-write] [--format=...]`.
func newWriteCmd() *cobra.Command {
	var (
		argsJSON   string
		format     string
		output     string
		maxItems   string
		allowWrite bool
	)
	cmd := &cobra.Command{
		Use:               "write <op_id>",
		Short:             "Invoke a write-class catalog op",
		Long:              "Invoke a write-class catalog op. --allow-write is required for the policy gate to admit the dispatch.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeOpIDByRisk("write"),
		RunE: func(cmd *cobra.Command, args []string) error {
			parsed, err := parseArgsJSON(argsJSON)
			if err != nil {
				return err
			}
			fmtSel, ferr := metaToolFormat(output, format)
			if ferr != nil {
				return ferr
			}
			itemCap, cerr := parseMaxItems(maxItems)
			if cerr != nil {
				return cerr
			}
			inv := &dispatch.Invocation{
				OpID:       args[0],
				Args:       parsed,
				AllowWrite: allowWrite,
				Caller:     dispatch.CallerCLI,
				MaxItems:   itemCap,
			}
			return dispatchAndRender(cmd, inv, "write", fmtSel)
		},
	}
	cmd.Flags().StringVar(&argsJSON, "args", "", "JSON object of op arguments")
	cmd.Flags().StringVar(&format, "format", "", "Output format (toon|json|raw)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Human output format: table|json|toon|csv|markdown|raw|value(<path>) (default: kernel TOON)")
	cmd.Flags().BoolVar(&allowWrite, "allow-write", false, "Authorise this write")
	registerMaxItemsFlag(cmd, &maxItems)
	return cmd
}

// newDestructiveCmd implements `gum destructive <op_id> [--args=JSON] --confirmed --token=<HMAC>`.
func newDestructiveCmd() *cobra.Command {
	var (
		argsJSON  string
		format    string
		output    string
		maxItems  string
		confirmed bool
		token     string
	)
	cmd := &cobra.Command{
		Use:               "destructive <op_id>",
		Short:             "Invoke a destructive op (requires a confirmation token)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeOpIDByRisk("destructive"),
		RunE: func(cmd *cobra.Command, args []string) error {
			parsed, err := parseArgsJSON(argsJSON)
			if err != nil {
				return err
			}
			fmtSel, ferr := metaToolFormat(output, format)
			if ferr != nil {
				return ferr
			}
			itemCap, cerr := parseMaxItems(maxItems)
			if cerr != nil {
				return cerr
			}
			inv := &dispatch.Invocation{
				OpID:              args[0],
				Args:              parsed,
				Confirmed:         confirmed,
				ConfirmationToken: token,
				AllowDestructive:  true,
				Caller:            dispatch.CallerCLI,
				MaxItems:          itemCap,
			}
			return dispatchAndRender(cmd, inv, "destructive", fmtSel)
		},
	}
	cmd.Flags().StringVar(&argsJSON, "args", "", "JSON object of op arguments")
	cmd.Flags().StringVar(&format, "format", "", "Output format (toon|json|raw)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Human output format: table|json|toon|csv|markdown|raw|value(<path>) (default: kernel TOON)")
	cmd.Flags().BoolVar(&confirmed, "confirmed", false, "Set the confirmed flag")
	cmd.Flags().StringVar(&token, "token", "", "HMAC-SHA256 confirmation token")
	registerMaxItemsFlag(cmd, &maxItems)
	return cmd
}

// newSearchCmd implements `gum search <query> [--top-k=N] [--format=json|table]`
// over the embedded catalog BM25 index. Default rendering is TTY-aware (gum-me29
// acceptance b / gum-4gey.9): table when stdout is a terminal, JSON otherwise.
func newSearchCmd() *cobra.Command {
	var (
		topK   int
		format string
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "BM25 search the embedded catalog (TTY table, pipe JSON)",
		Example: "  # Find ops by keyword (table on a TTY, JSON when piped)\n" +
			"  gum search gmail messages\n" +
			"  gum search \"calendar events\" | jq '.results[].op_id'",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := joinArgs(args)
			snap := loadCatalog()
			out := cmd.OutOrStdout()
			fmtSel := resolveOutputFormat(format, out)

			if snap == nil || len(snap.Ops) == 0 {
				if fmtSel == "table" {
					_, _ = fmt.Fprintln(out, "no results (catalog empty)")
					return nil
				}
				return writeJSON(out, searchJSONEnvelope(query, []embed.SearchResult{}))
			}
			idx, err := embed.Build(snap)
			if err != nil {
				return fmt.Errorf("build search index: %w", err)
			}
			results := idx.Search(query, topK)

			if fmtSel == "table" {
				renderSearchTable(out, results)
				return nil
			}
			return writeJSON(out, searchJSONEnvelope(query, results))
		},
	}
	cmd.Flags().IntVar(&topK, "top-k", 10, "Maximum number of results")
	cmd.Flags().StringVar(&format, "format", "", "Output format: json|table (default: TTY=table, pipe=json)")
	return cmd
}

// searchJSONEnvelope builds the spec §12 root for `gum search --format=json`:
// `{"query", "results", "on_empty_message"?}`. It previously emitted only
// `results`, so a consumer could not tell which query produced a hit set, and
// an empty result set carried no explanation.
//
// A nil slice is normalized to [] so the key is always an array and never
// null; consumers never have to special-case nil (gum-l0op #1). The message
// message is the one the §9.4 implicit gum.search_apis profile uses, so the CLI
// and the MCP tool say the same thing for the same empty query.
func searchJSONEnvelope(query string, results []embed.SearchResult) map[string]any {
	if results == nil {
		results = []embed.SearchResult{}
	}
	env := map[string]any{"query": query, "results": results}
	if len(results) == 0 {
		env["on_empty_message"] = mcp.SearchNoResultsMessage
	}
	return env
}

// renderSearchTable prints BM25 results as a compact aligned table for human
// reading. Columns: op_id, risk, auth, summary (truncated). No external deps;
// %-*s padding gives stable alignment across terminals.
func renderSearchTable(w io.Writer, results []embed.SearchResult) {
	if len(results) == 0 {
		_, _ = fmt.Fprintln(w, "no results")
		return
	}
	opWidth := len("OP_ID")
	for _, r := range results {
		if len(r.OpID) > opWidth {
			opWidth = len(r.OpID)
		}
	}
	_, _ = fmt.Fprintf(w, "%-*s  %-12s  %-12s  %s\n", opWidth, "OP_ID", "RISK", "AUTH", "SUMMARY")
	for _, r := range results {
		summary := r.Summary
		if runes := []rune(summary); len(runes) > 80 {
			summary = string(runes[:77]) + "..."
		}
		_, _ = fmt.Fprintf(w, "%-*s  %-12s  %-12s  %s\n", opWidth, r.OpID, r.RiskClass, r.AuthStrategy, summary)
	}
}

// newDescribeCmd implements `gum describe <op_id>` against the embedded catalog.
// Output includes a synthesised example_args block (gum-4gey.10) so callers
// see a runnable shape they can paste into `gum read --args=...`.
func newDescribeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "describe <op_id>",
		Short: "Return the catalog entry for an op_id (with example_args)",
		Example: "  # Inspect an op's schema, scopes, and example_args\n" +
			"  gum describe gmail.users.messages.list",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeOpIDByRisk(""),
		RunE: func(cmd *cobra.Command, args []string) error {
			snap := loadCatalog()
			if snap == nil {
				return fmt.Errorf("OP_NOT_FOUND: %s (catalog not loaded)", args[0])
			}
			for i := range snap.Ops {
				op := &snap.Ops[i]
				if op.OpID == args[0] {
					return writeJSON(cmd.OutOrStdout(), map[string]any{
						"op":           op,
						"example_args": synthesizeExampleArgs(op),
					})
				}
			}
			return fmt.Errorf("OP_NOT_FOUND: %s", args[0])
		},
	}
}

// synthesizeExampleArgs builds a best-effort args map from the op's metadata
// so `gum describe` shows a runnable shape (gum-4gey.10). Three signal
// sources, in priority order:
//
//  1. params_required (first alternative group only — the catalog spec
//     records alternatives, but for a "here's a starting point" example
//     we pick the first).
//  2. request_fields marked required:true — the authoritative per-field
//     schema. An example that omits one of these is a failing call, and the
//     example is what callers paste (gum-uvw3).
//  3. URL-template placeholders in the default variant's binding.http.path
//     (e.g. "/gmail/v1/users/{userId}/messages" → "userId").
//  4. op.example_args, the curator's overlay, applied last so it wins. The
//     three sources above cover required fields; this one carries the optional
//     fields whose omission changes what the call asks (gum-ksx1).
//
// Values are placeholders, not concrete defaults: a single string parameter
// named "user_id" becomes "<user_id>", a name that smells like a page size
// becomes the integer 10. Enum fields get their first legal value. Composite
// types get a correctly-typed empty shell ([] / {}) rather than a string
// sigil, so a pasted example fails schema validation on the missing leaf
// rather than on the container's type.
func synthesizeExampleArgs(op *catalog.Op) map[string]any {
	out := map[string]any{}
	var required []string
	if len(op.ParamsRequired) > 0 {
		required = op.ParamsRequired[0]
	}
	for _, name := range required {
		out[name] = exampleValueFor(name)
	}
	// Every request field the catalog marks required must appear. Typed here
	// because request_fields carries type/item_type/enum; params_required is
	// names only.
	for i := range op.RequestFields {
		f := &op.RequestFields[i]
		if !f.Required {
			continue
		}
		if _, already := out[f.Name]; already {
			continue
		}
		out[f.Name] = exampleValueForField(f)
	}
	// Path-template fallback: pulls placeholders the binding declared even
	// when the curator did not surface them in params_required.
	v := defaultVariant(op)
	if v != nil && v.Binding != nil && v.Binding.HTTP != nil {
		for _, name := range pathTemplateParams(v.Binding.HTTP.Path) {
			if _, already := out[name]; already {
				continue
			}
			out[name] = exampleValueFor(name)
		}
	}
	// Curated overlay, applied last so a curator can correct a placeholder the
	// passes above chose. It adds optional fields too, which is the whole point:
	// the required-field passes cannot know that omitting Keyword Planner geo
	// returns worldwide figures the response does not mark.
	for name, value := range op.ExampleArgs {
		out[name] = value
	}
	return out
}

// pathTemplateParams returns the {placeholder} names in p in order. Empty
// when p has no template segments. Used by synthesizeExampleArgs.
//
// The URI-template reserved-expansion marker ("{+resourceName}") is stripped:
// the executor binds the arg under the bare name (see typedrestsdk
// pathParamNames), so an example keyed "+resourceName" names an arg that no
// op accepts.
func pathTemplateParams(p string) []string {
	var names []string
	for i := 0; i < len(p); i++ {
		if p[i] != '{' {
			continue
		}
		j := i + 1
		for j < len(p) && p[j] != '}' {
			j++
		}
		if j >= len(p) {
			break
		}
		name := strings.TrimPrefix(p[i+1:j], "+")
		if name != "" {
			names = append(names, name)
		}
		i = j
	}
	return names
}

// exampleValueForField returns a correctly-typed placeholder for one request
// field. Composite types yield an empty shell of the right shape; scalars
// fall through to the name heuristic in exampleValueFor.
func exampleValueForField(f *catalog.RequestField) any {
	switch f.Type {
	case "array":
		return []any{exampleElementFor(f)}
	case "object":
		return map[string]any{}
	}
	if len(f.Enum) > 0 {
		return f.Enum[0]
	}
	switch f.Type {
	case "integer", "number":
		if n, ok := exampleValueFor(f.Name).(int); ok {
			return n
		}
		return 1
	case "boolean":
		return false
	}
	return exampleValueFor(f.Name)
}

// exampleElementFor returns the placeholder for one element of an array field,
// typed by item_type. Unknown or absent item_type falls back to the name sigil.
func exampleElementFor(f *catalog.RequestField) any {
	switch f.ItemType {
	case "object":
		return map[string]any{}
	case "array":
		return []any{}
	case "integer", "number":
		return 1
	case "boolean":
		return false
	}
	if len(f.Enum) > 0 {
		return f.Enum[0]
	}
	return "<" + f.Name + ">"
}

// exampleValueFor maps a parameter name to a plausible placeholder. Heuristic
// only — strings that look like page sizes get 10, anything else gets a
// "<name>" sigil so the caller knows to substitute. Kept conservative
// rather than clever; full type-aware synthesis lives behind gum-wcwn.
func exampleValueFor(name string) any {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, "page_size"), lower == "pagesize", strings.HasSuffix(lower, "_count"):
		return 10
	case lower == "user_id" || lower == "userid":
		return "me"
	case strings.HasSuffix(lower, "_enabled"), strings.HasPrefix(lower, "include_"):
		return false
	}
	return "<" + name + ">"
}

// addDestructiveArgs puts the --destructive-budget and --destructive-scope flag
// values into the gum.code arg map in the shape the Risor adapter reads: an int
// budget and a []any of {op_id, resource_key} maps. The adapter type-asserts the
// scope to []any, so a []map[string]any would be dropped without an error.
//
// It rejects either flag without --allow-destructive, because the adapter reads
// both only when allow_destructive is true and the flags would otherwise be
// silently inert. The 1..20 budget range and the 20-entry scope cap are policy
// (spec §6.1.1) and stay in the adapter, where MCP callers pass through too.
func addDestructiveArgs(args map[string]any, allowDestructive bool, budget int, scope []string) error {
	if !allowDestructive {
		if budget != 0 {
			return errors.New("--destructive-budget requires --allow-destructive")
		}
		if len(scope) > 0 {
			return errors.New("--destructive-scope requires --allow-destructive")
		}
		return nil
	}

	args["destructive_budget"] = budget
	if len(scope) == 0 {
		return nil
	}

	entries := make([]any, 0, len(scope))
	for _, raw := range scope {
		opID, resourceKey, _ := strings.Cut(raw, ":")
		if opID == "" {
			return fmt.Errorf("--destructive-scope %q: expected op_id[:resource_key]", raw)
		}
		entries = append(entries, map[string]any{"op_id": opID, "resource_key": resourceKey})
	}
	args["destructive_scope"] = entries
	return nil
}

// codeInvocationArgs builds the argument map the `gum code` CLI dispatches as
// gum.code. Every key it can emit must be a declared gum.code parameter:
// step 1 rejects an unknown argument before the sandbox starts, so a flag that
// stamps an undeclared key breaks every invocation that uses it.
// TestCodeInvocationArgsAreDeclared holds that line.
func codeInvocationArgs(language, source string, allowDestructive bool, budget int, scope []string) (map[string]any, error) {
	args := map[string]any{
		"language": language,
		"source":   source,
	}
	if err := addDestructiveArgs(args, allowDestructive, budget, scope); err != nil {
		return nil, err
	}
	return args, nil
}

// newCodeCmd implements `gum code <script> [--allow-write] [--allow-destructive]`.
// The script may be inline or @path/to/file.risor.
func newCodeCmd() *cobra.Command {
	var (
		allowWrite        bool
		allowDestructive  bool
		destructiveBudget int
		destructiveScope  []string
		language          string
		yes               bool
		confirmed         bool
		token             string
		format            string
		output            string
	)
	cmd := &cobra.Command{
		Use:   "code <script-or-@file>",
		Short: "Run a Risor v2 script in the sandbox",
		Long: `Run a Risor v2 script in the gum sandbox.

The sandbox is deliberately small: there is NO filesystem, os/exec, or raw
network access, and Risor v2 has NO for/while/loop keyword; iterate with the
stdlib instead (range(), list().each(), .map()).

Catalog access is provided through these injected builtins:

  gum_call(op_id, args)              Invoke a catalog op; returns its result.
                                     Destructive ops require a prior
                                     gum_confirm_destructive + --allow-destructive.
  gum_search(query)                  BM25-search the catalog; returns a list.
  gum_confirm_destructive(op_id, key) Arm a one-shot destructive confirmation.
  gum_parallel(calls)                Fan out a list of {op_id, args} concurrently.
  gum_print(value)                   Emit a value to the response body.
  gum_http_get(url)                  HTTPS GET to an allowlisted host.

Scripts may be passed inline or as @path/to/file.risor.`,
		Example: `  # Inline: search the catalog and print the first hit.
  gum code 'let hits = gum_search("send email"); gum_print(hits)'

  # Iterate with .each (Risor has no for loop) over parallel results.
  gum code 'gum_print(gum_parallel([{"op_id": "gmail.users.labels.list", "args": {"userId": "me"}}]))'

  # Read a write-class op behind the policy gate.
  gum code --allow-write @./script.risor`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			source, err := readScriptArg(args[0])
			if err != nil {
				return err
			}
			fmtSel, ferr := metaToolFormat(output, format)
			if ferr != nil {
				return ferr
			}
			invArgs, err := codeInvocationArgs(language, source, allowDestructive, destructiveBudget, destructiveScope)
			if err != nil {
				return err
			}
			if cerr := confirmCodeElevation(cmd.InOrStdin(), cmd.ErrOrStderr(), yes, confirmed, allowWrite, allowDestructive); cerr != nil {
				return printDispatchError(cmd.ErrOrStderr(), "", cerr)
			}
			inv := &dispatch.Invocation{
				OpID:              "gum.code",
				Args:              invArgs,
				AllowWrite:        allowWrite,
				AllowDestructive:  allowDestructive,
				Confirmed:         confirmed,
				ConfirmationToken: token,
				Caller:            dispatch.CallerCLI,
				Format:            fmtSel,
			}
			// Consent is collected above, so the kernel's confirmation
			// handshake runs inside the CLI rather than on the operator's
			// keyboard. Read-only runs never reach that gate.
			factory := newCodeToolDispatcher
			if allowWrite || allowDestructive {
				factory = newCodeConsentDispatcher
			}
			return dispatchToWriterWithFactory(cmd.Context(), resolveProfileFlag(cmd), cmd.OutOrStdout(), cmd.ErrOrStderr(), inv, "", factory)
		},
	}
	cmd.Flags().BoolVar(&allowWrite, "allow-write", false, "Authorise sandbox writes")
	cmd.Flags().BoolVar(&allowDestructive, "allow-destructive", false, "Authorise destructive sandbox ops")
	cmd.Flags().IntVar(&destructiveBudget, "destructive-budget", 0, "Maximum destructive calls the script may make (1..20); required with --allow-destructive")
	cmd.Flags().StringArrayVar(&destructiveScope, "destructive-scope", nil, "Narrow destructive calls to op_id[:resource_key]; repeatable, at most 20 entries")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm --allow-write/--allow-destructive without a prompt (required when stdin is not a terminal)")
	cmd.Flags().BoolVar(&confirmed, "confirmed", false, "Set the signed-confirmation flag for elevated sandbox ops")
	cmd.Flags().StringVar(&token, "token", "", "Confirmation token returned by a prior elevated gum code attempt")
	cmd.Flags().StringVar(&language, "language", "risor", "Sandbox language (only risor)")
	cmd.Flags().StringVar(&format, "format", "", "Output format (toon|json|raw)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format: json|toon|raw (raw script output remains raw)")
	return cmd
}

// confirmCodeElevation applies the spec §6.1 bare-CLI confirmation rule for
// `gum code`. Either capability flag needs consent before the sandbox runs: on
// a terminal gum prompts on stderr and accepts only y, and in a non-interactive
// session --yes is the only way through. Read-only scripts confirm nothing.
// A refusal is REQUIRES_CONFIRMATION, raised before dispatch.
//
// An explicit --confirmed already states the same intent, so it satisfies the
// gate and the kernel then judges the token that came with it.
func confirmCodeElevation(in io.Reader, errW io.Writer, yes, confirmed, allowWrite, allowDestructive bool) *dispatch.StructuredError {
	if !allowWrite && !allowDestructive {
		return nil
	}
	if yes || confirmed {
		return nil
	}
	if !codeStdinIsTTY(in) {
		return codeConsentRequired(allowDestructive)
	}

	_, _ = fmt.Fprintf(errW, "gum code %s lets this script change your data. Continue? [y/N]: ",
		codeElevationFlag(allowDestructive))
	answer, rerr := bufio.NewReader(in).ReadString('\n')
	if rerr != nil && answer == "" {
		return codeConsentRequired(allowDestructive)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}
	return codeConsentRequired(allowDestructive)
}

func codeElevationFlag(allowDestructive bool) string {
	if allowDestructive {
		return "--allow-destructive"
	}
	return "--allow-write"
}

// codeConsentRequired is the terminal envelope for an unconfirmed elevated
// run. The hint names --yes because spec §6.1 keeps confirmation_token an
// MCP-stdio construct: a CLI operator never types one.
func codeConsentRequired(allowDestructive bool) *dispatch.StructuredError {
	purpose := dispatch.ConfirmationPurposeCodeWrite
	if allowDestructive {
		purpose = dispatch.ConfirmationPurposeCodeDestroy
	}
	return dispatch.NewStructuredError(dispatch.ErrCodeRequiresConfirmation,
		"gum code "+codeElevationFlag(allowDestructive)+" needs confirmation before the sandbox runs").
		WithDetail("op_id", "gum.code").
		WithDetail("confirmation_purpose", purpose).
		WithDetail("hint", "re-run with --yes, or answer y at the prompt when stdin is a terminal").
		WithRetryable(false)
}

// newCodeConsentDispatcher wraps the code dispatcher for a run the operator
// already consented to.
func newCodeConsentDispatcher(profile string) dispatch.Dispatcher {
	return codeConsentDispatcher{inner: newCodeToolDispatcher(profile)}
}

// codeConsentDispatcher finishes the §6.1.2 confirmation handshake on behalf of
// an operator who already answered y or passed --yes. The policy gate rejects
// first contact before anything executes, so echoing the kernel's own token
// once is safe and keeps confirmation_token off the CLI surface. Any other
// error, and a second REQUIRES_CONFIRMATION, pass through unchanged.
type codeConsentDispatcher struct{ inner dispatch.Dispatcher }

func (c codeConsentDispatcher) Dispatch(ctx context.Context, inv *dispatch.Invocation) (*dispatch.ShapedResponse, error) {
	res, err := c.inner.Dispatch(ctx, inv)
	if err == nil || inv.Confirmed {
		return res, err
	}
	issued := confirmationTokenOf(err)
	if issued == "" {
		return res, err
	}

	retry := *inv
	retry.Confirmed = true
	retry.ConfirmationToken = issued
	return c.inner.Dispatch(ctx, &retry)
}

// confirmationTokenOf returns the token a REQUIRES_CONFIRMATION envelope
// carries, or "" for every other error.
func confirmationTokenOf(err error) string {
	var se *dispatch.StructuredError
	if !errors.As(err, &se) || se.ErrCode != dispatch.ErrCodeRequiresConfirmation {
		return ""
	}
	issued, _ := se.Detail["confirmation_token"].(string)
	return issued
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func joinArgs(args []string) string {
	return strings.Join(args, " ")
}

// readScriptArg returns the script body. If raw starts with '@', it is treated
// as a path to a file containing the script.
func readScriptArg(raw string) (string, error) {
	if len(raw) > 0 && raw[0] == '@' {
		b, err := os.ReadFile(raw[1:])
		if err != nil {
			return "", fmt.Errorf("read script file: %w", err)
		}
		return string(b), nil
	}
	return raw, nil
}
