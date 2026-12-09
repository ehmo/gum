// Package gain provides the gum gain ledger: an append-only JSONL file recording
// token-savings metrics for each dispatch invocation.
//
// Ledger path: <XDG_DATA_HOME|~/.local/share>/gum/<profile>/gain-ledger.jsonl
// (default; override via NewLedger).
// Rotation: the file is rotated when it exceeds 100 MB; the old file is renamed
// to gain-ledger-<unix-timestamp>.jsonl. The read path reads the archived
// segments together with the live file, so rotation never drops a window from
// `gum gain`. The threshold is a fixed size, not a time schedule; nothing in
// the spec ties it to the §11 audit-log retention window.
//
// Token counting uses cl100k_base via github.com/tiktoken-go/tokenizer v0.7.0.
//
// Ledger record shape is normative per spec §12.3:
//   - The first record in every file is a header:
//     {"record_type":"header","schema_version":1,"tokenizer":"cl100k_base"}
//   - Every subsequent record is an entry with record_type:"entry" and the
//     fields enumerated on Entry below.
//   - The gum_parallel outer sentinel entry uses fixed values
//     (op_id="gum_parallel", op_family="gum_parallel", variant_id=null,
//     output_profile=null, auth_subject_fingerprint="batch") — see
//     NewGumParallelOuterEntry.
package gain

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ehmo/gum/internal/profile"
	"github.com/tiktoken-go/tokenizer"
)

// Record type sentinels and tokenizer name pinned by spec §12.3.
const (
	RecordTypeHeader = "header"
	RecordTypeEntry  = "entry"
	TokenizerName    = "cl100k_base"
	SchemaVersion    = 1
)

// OpIDGumParallel is the §12.3 sentinel op_id and op_family of the outer
// entry that records one gum_parallel batch's MCP round-trip.
const OpIDGumParallel = "gum_parallel"

// The two §12.3 baseline_method values. Only fixture-backed entries are
// reproducible, so §12.3 "Savings-claim accounting" gates the release on
// BaselineFixtureReplay entries alone and excludes BaselineEstimated ones.
const (
	BaselineFixtureReplay = "fixture_replay"
	BaselineEstimated     = "estimated"
)

// LedgerFileName is the ledger's basename inside a profile data directory.
// Callers that know the active profile join it onto profile.Name.DataDir();
// spec §12.3 puts the ledger at <XDG_DATA_HOME>/gum/<profile>/, one file per
// profile, so a team profile's evidence never mixes with the default one's.
const LedgerFileName = "gain-ledger.jsonl"

// DefaultPath returns the spec §12.3 ledger path for one profile:
// <XDG_DATA_HOME|~/.local/share>/gum/<profile>/gain-ledger.jsonl.
//
// The profile segment is load-bearing. Without it every profile appended to
// one shared file, so a team profile's evidence and a personal profile's
// evidence produced a single gain figure that described neither, and
// `gum --profile work gain` reported calls the work profile never made.
func DefaultPath(name profile.Name) (string, error) {
	dir, err := name.DataDir()
	if err != nil {
		return "", fmt.Errorf("gain: resolve data dir: %w", err)
	}
	return filepath.Join(dir, LedgerFileName), nil
}

// maxLedgerSize is the soft size threshold that triggers automatic rotation
// in Append. Declared as a package-level var (not const) so package-internal
// tests can shrink it to exercise the rotation branch without writing 100 MB.
var maxLedgerSize int64 = 100 * 1024 * 1024

// maxLedgerLineBytes caps one JSONL record on the read path. bufio.Scanner
// defaults to 64 KiB and stops the whole scan on a longer line, which would
// drop every entry after an unusually long args_hash-bearing record rather
// than just that one.
const maxLedgerLineBytes = 4 * 1024 * 1024

// Header is the first JSONL record written to every gain-ledger file
// (spec §12.3 line "first JSONL record is a header"). It pins the
// tokenizer identity so historical entries remain comparable across
// tokenizer changes.
type Header struct {
	RecordType    string `json:"record_type"`
	SchemaVersion int    `json:"schema_version"`
	Tokenizer     string `json:"tokenizer"`
}

// NewHeader returns the canonical v1/cl100k_base header.
func NewHeader() Header {
	return Header{
		RecordType:    RecordTypeHeader,
		SchemaVersion: SchemaVersion,
		Tokenizer:     TokenizerName,
	}
}

// Entry is a single gain-ledger record (record_type="entry") as specified
// in §12.3. Required fields have no omitempty so zero values round-trip;
// optional fields use omitempty per the spec's "optional" annotation.
//
// VariantID and OutputProfile are *string so a gum_parallel outer entry
// can emit JSON null (spec §12.3 outer-entry contract); inner entries
// pass non-nil pointers.
type Entry struct {
	// Session is the 8-character hex prefix of the session token.
	Session string `json:"session"`

	// OpID is the catalog op_id, e.g. "gmail.users.messages.list".
	// For the parallel outer sentinel this is the literal "gum_parallel".
	OpID string `json:"op_id"`

	// VariantID is the resolved variant_id. Null for parallel outer entries.
	VariantID *string `json:"variant_id"`

	// OutputProfile is the resolved expression-profile id. Null for parallel
	// outer entries (the batch has no single profile).
	OutputProfile *string `json:"output_profile"`

	// ArgsHash is the SHA-256 hex digest of the JCS-canonical args (§10.0).
	// For the parallel outer this is the digest of the full batch args canonical.
	ArgsHash string `json:"args_hash"`

	// AuthSubjectFingerprint is the per-credential identity dimension
	// (§10.0.1). For parallel outer entries this is the literal "batch".
	AuthSubjectFingerprint string `json:"auth_subject_fingerprint"`

	// RequestTokens is the cl100k_base token count of the outgoing request.
	RequestTokens int `json:"request_tokens"`

	// ResponseTokens is the cl100k_base token count of the incoming response.
	ResponseTokens int `json:"response_tokens"`

	// RawTokens is the cl100k_base token count of the raw upstream response
	// body before any expression-pipeline shaping. For the parallel outer
	// sentinel this is always 0.
	RawTokens int `json:"raw_tokens"`

	// ShapedTokens is the cl100k_base token count of the post-shaping body.
	// For the parallel outer sentinel this equals request_tokens+response_tokens.
	ShapedTokens int `json:"shaped_tokens"`

	// CacheStatus is one of "miss", "hit", "semantic", "etag_304",
	// "not_applicable". Parallel outer entries use "not_applicable".
	// "etag_304" is the §10.2 conditional-request answer: the caller holds a
	// valid ETag, upstream sent 304, and response_tokens is 0 while
	// raw_tokens still carries the body the caller did not have to receive.
	CacheStatus string `json:"cache_status"`

	// FieldMaskStatus is one of "applied", "skipped", "not_applicable".
	// Parallel outer entries use "not_applicable".
	FieldMaskStatus string `json:"field_mask_status"`

	// ServedFromCache is true when the response body came from cache rather
	// than the wire. A §10.2 `etag_304` row sets it although a conditional
	// request did go upstream: that request returned no body.
	// Parallel outer entries are always false.
	ServedFromCache bool `json:"served_from_cache"`

	// IsRetry is true when this call repeats a prior session+op_family+
	// args_hash within 5 minutes. Parallel outer entries are always false.
	IsRetry bool `json:"is_retry"`

	// OpFamily is op_id with the terminal method stripped, e.g.
	// "gmail.users.messages". For the parallel outer sentinel this is
	// the literal "gum_parallel".
	OpFamily string `json:"op_family"`

	// BaselineMethod is "fixture_replay" for fixture-backed entries and
	// "estimated" for live entries excluded from release-gating claims.
	BaselineMethod string `json:"baseline_method"`

	// BenchmarkFixtureID identifies the fixture (only when
	// baseline_method="fixture_replay").
	BenchmarkFixtureID string `json:"benchmark_fixture_id,omitempty"`

	// BatchID groups the outer + N inner entries from one gum_parallel call.
	BatchID string `json:"batch_id,omitempty"`

	// BatchIndex is the 0-based position within the batch (inner entries only).
	// *int so zero is meaningful while absence is JSON-omitted.
	BatchIndex *int `json:"batch_index,omitempty"`

	// ElementCount is N (parallel outer entries only).
	ElementCount *int `json:"element_count,omitempty"`

	// ErrorCode is set on failed dispatches.
	ErrorCode string `json:"error_code,omitempty"`

	// Cancelled is true when the enclosing context was cancelled after the
	// batch dispatch began.
	Cancelled bool `json:"cancelled,omitempty"`

	// Timestamp is the RFC3339-UTC wall-clock time at which Append wrote
	// this entry. omitempty so historical ledgers written before this field
	// existed parse cleanly; StatsBetween treats absent timestamps as
	// unfiltered (always included) so --since/--until never silently drops
	// old evidence.
	Timestamp string `json:"ts,omitempty"`
}

// entryAlias is a method-stripped alias used by MarshalJSON to avoid
// recursing into Entry.MarshalJSON when emitting the on-wire envelope.
type entryAlias Entry

// entryWire is the on-wire envelope: it injects record_type:"entry" as the
// first field and delegates the rest to Entry's natural marshaling.
type entryWire struct {
	RecordType string `json:"record_type"`
	entryAlias
}

// MarshalJSON injects record_type="entry" at the head of every Entry
// serialization, matching the spec §12.3 wire contract.
func (e Entry) MarshalJSON() ([]byte, error) {
	return json.Marshal(entryWire{RecordType: RecordTypeEntry, entryAlias: entryAlias(e)})
}

// NewGumParallelOuterEntry constructs the spec §12.3 normative outer
// sentinel entry for a single gum_parallel call. Callers fill batchID
// (8-char hex), argsHash (SHA-256 of the batch args canonical), n
// (element count), requestTokens / responseTokens (outer tools/call
// envelope cost), and baselineMethod ("fixture_replay" or "estimated").
//
// All sentinel constants come straight from §12.3:
//
//	op_id                  = "gum_parallel"
//	variant_id             = null
//	output_profile         = null
//	auth_subject_fingerprint = "batch"
//	op_family              = "gum_parallel"
//	raw_tokens             = 0
//	shaped_tokens          = request_tokens + response_tokens
//	cache_status           = "not_applicable"
//	field_mask_status      = "not_applicable"
//	served_from_cache      = false
//	is_retry               = false
func NewGumParallelOuterEntry(session, batchID, argsHash string, n, requestTokens, responseTokens int, baselineMethod string) Entry {
	elem := n
	return Entry{
		Session:                session,
		OpID:                   OpIDGumParallel,
		VariantID:              nil,
		OutputProfile:          nil,
		ArgsHash:               argsHash,
		AuthSubjectFingerprint: "batch",
		RequestTokens:          requestTokens,
		ResponseTokens:         responseTokens,
		RawTokens:              0,
		ShapedTokens:           requestTokens + responseTokens,
		CacheStatus:            "not_applicable",
		FieldMaskStatus:        "not_applicable",
		ServedFromCache:        false,
		IsRetry:                false,
		OpFamily:               OpIDGumParallel,
		BaselineMethod:         baselineMethod,
		BatchID:                batchID,
		ElementCount:           &elem,
	}
}

// IsParallelOuter reports whether e is the §12.3 gum_parallel outer sentinel:
// the row that carries one batch's MCP round-trip cost rather than any op's
// shaping result. Its raw_tokens is 0 and its shaped_tokens is pure overhead,
// so the diagnostic per-op figure has to leave it out.
func (e Entry) IsParallelOuter() bool {
	return e.OpFamily == OpIDGumParallel
}

// Subtotal is a savings subtotal over one subset of ledger entries: the naive
// baseline the subset would have cost and the tokens it actually saved.
type Subtotal struct {
	// TokensIn is the sum of raw_tokens over the subset.
	TokensIn int64 `json:"tokens_in"`

	// TokensSaved is the sum of (raw_tokens - shaped_tokens) over the subset.
	// It is negative when the subset spends more than it saves, which is what
	// a batch of cheap ops under an expensive envelope looks like.
	TokensSaved int64 `json:"tokens_saved"`
}

// Pct returns the savings percentage, or nil when the subset has no baseline
// to divide by. GainResult types end_to_end_savings and
// per_op_shaping_savings as number-or-null for exactly that case: no
// reproducible evidence is not the same claim as zero savings.
func (s Subtotal) Pct() *float64 {
	if s.TokensIn <= 0 {
		return nil
	}
	pct := float64(s.TokensSaved) / float64(s.TokensIn) * 100
	return &pct
}

// Stats summarises gains across all entries in the ledger.
type Stats struct {
	// TotalCalls is the number of ledger entries.
	TotalCalls int64 `json:"total_calls"`

	// TotalTokensIn is the sum of RawTokens across all entries
	// (the naive-baseline denominator for aggregate savings %).
	TotalTokensIn int64 `json:"total_tokens_in"`

	// TotalTokensSaved is the sum of (RawTokens - ShapedTokens) across all entries.
	TotalTokensSaved int64 `json:"total_tokens_saved"`

	// AggregateSavingsPct is TotalTokensSaved / TotalTokensIn (0 when TotalTokensIn == 0).
	// This is the release-gate metric per spec §2 ("≥80% reduction in MCP-layer tokens"),
	// not MeanSavingsPerCall which is per-call mean of absolute deltas.
	AggregateSavingsPct float64 `json:"aggregate_savings_pct"`

	// MeanSavingsPerCall is TotalTokensSaved / TotalCalls (0 when TotalCalls == 0).
	MeanSavingsPerCall float64 `json:"mean_savings_per_call"`

	// P50, P95, P99 are the 50th, 95th, and 99th percentile per-call token savings.
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	P99 int64 `json:"p99"`

	// The three fields below are json:"-" on purpose. `gum gain --format=json`
	// prints Stats verbatim, and spec §12.3 defines that surface as
	// #/$defs/GainResult, whose savings-accounting keys are
	// end_to_end_savings, per_op_shaping_savings and
	// batch_envelope_overhead. Exporting the raw subtotals there would add a
	// fourth spelling of the same numbers that no schema describes.
	//
	// Release is the fixture-backed subtotal (baseline_method="fixture_replay"),
	// gum_parallel outer entries included. §12.3 excludes estimated entries
	// from release-gating claims, so `end_to_end_savings` reads this subtotal
	// and not TotalTokensIn/TotalTokensSaved, which cover the whole window.
	Release Subtotal `json:"-"`

	// ReleaseInner is Release with gum_parallel outer entries removed: the
	// same calls priced as if the MCP envelope were free. It is the
	// diagnostic `per_op_shaping_savings`, which §12.3 forbids gating on.
	ReleaseInner Subtotal `json:"-"`

	// BatchEnvelopeTokens is what the fixture-backed gum_parallel outer
	// entries cost: the difference between ReleaseInner and Release, reported
	// as the positive magnitude `batch_envelope_overhead`.
	BatchEnvelopeTokens int64 `json:"-"`
}

// Ledger is an append-only gain ledger backed by a JSONL file.
type Ledger struct {
	path string
	file *os.File
	mu   sync.Mutex

	// entries is the read-side view, populated on the first Stats call and
	// kept current by Append thereafter. loaded distinguishes "no entries on
	// disk" from "not read yet", so an empty ledger is not re-scanned on
	// every Stats call.
	loaded  bool
	entries []Entry

	// logger is the §14.1 rule 2 injection point, set by
	// NewLedgerWithLogger. nil means slog.Default().
	logger *slog.Logger
}

// log returns the injected logger, or slog.Default() when the ledger was
// built with NewLedger. Every diagnostic in this package goes through it, so
// a ledger opened with slog.New(slog.DiscardHandler) emits nothing.
func (l *Ledger) log() *slog.Logger {
	if l.logger != nil {
		return l.logger
	}
	return slog.Default()
}

// ensureLoadedLocked reads the on-disk ledger into l.entries once. Caller
// must hold l.mu.
//
// A read error leaves l.entries empty and marks the ledger loaded: Stats has
// no error return, and a torn line must not make `gum gain` spin re-parsing a
// file it cannot finish.
func (l *Ledger) ensureLoadedLocked() {
	if l.loaded {
		return
	}
	l.loaded = true

	// Archived segments first, oldest to newest, then the live file. Rotation
	// moves a full window out of l.path; skipping the archives would drop
	// every call made before the last rotation from `gum gain`.
	for _, seg := range rotatedSegmentPaths(l.path) {
		l.readSegmentLocked(seg)
	}
	l.readSegmentLocked(l.path)
}

// readSegmentLocked appends every entry record in one ledger file to
// l.entries. Caller must hold l.mu.
func (l *Ledger) readSegmentLocked(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	if info, statErr := f.Stat(); statErr == nil && info.IsDir() {
		return
	}

	scanner := bufio.NewScanner(f)
	// A single entry can exceed bufio's 64 KiB default line cap once a
	// response body's op args are long; a dropped line silently understates
	// the savings figure.
	scanner.Buffer(make([]byte, 0, 64*1024), maxLedgerLineBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		// Skip header records; only entries contribute to Stats.
		var head struct {
			RecordType string `json:"record_type"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			continue
		}
		if head.RecordType != RecordTypeEntry {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err == nil {
			l.entries = append(l.entries, e)
		}
	}
	if err := scanner.Err(); err != nil {
		l.log().Warn("gain: scan ledger", "path", path, "err", err)
	}
}

// cachedCodec holds the cached tokenizer to avoid repeated initialization.
var (
	codecOnce      sync.Once
	cachedCodec    tokenizer.Codec
	cachedCodecErr error
)

func getCodec() (tokenizer.Codec, error) {
	codecOnce.Do(func() {
		cachedCodec, cachedCodecErr = tokenizer.Get(tokenizer.Cl100kBase)
	})
	return cachedCodec, cachedCodecErr
}

// MeasureTokensCl100k counts the cl100k_base tokens in data using the
// tiktoken-go/tokenizer library. Returns an error if the tokenizer cannot
// be initialised or the data cannot be encoded.
func MeasureTokensCl100k(data []byte) (int, error) {
	codec, err := getCodec()
	if err != nil {
		return 0, fmt.Errorf("gain: init tokenizer: %w", err)
	}
	ids, _, err := codec.Encode(string(data))
	if err != nil {
		return 0, fmt.Errorf("gain: tokenize: %w", err)
	}
	return len(ids), nil
}

// NewLedger opens (or creates) a gain ledger at path.
// If path is "" the default profile's path (see DefaultPath) is used.
// The parent directory is created with 0o755 permissions if it does not exist.
//
// A spec §12.3 header record is written as the first line of any file that
// is empty when opened (newly created or pre-existing 0-byte).
//
// Opening does not read the existing file. Every dispatch opens the ledger to
// append one line, and the ledger rotates at 100 MB, so scanning at open cost
// every `gum call` a parse of up to 100 MB of JSONL before it did any work.
// The Stats readers load on first use instead (see ensureLoadedLocked).
func NewLedger(path string) (*Ledger, error) {
	return NewLedgerWithLogger(path, nil)
}

// NewLedgerWithLogger is NewLedger with the §14.1 rule 2 logger injected.
// A nil logger leaves the ledger on slog.Default(). The logger is a
// constructor parameter rather than a post-construction setter because
// opening the ledger can already emit a warning: a chmod that cannot narrow
// an inherited 0o644 file reports through this logger, before any caller has
// a *Ledger to set a field on.
func NewLedgerWithLogger(path string, logger *slog.Logger) (*Ledger, error) {
	lg := logger
	if lg == nil {
		lg = slog.Default()
	}
	if path == "" {
		p, err := DefaultPath(profile.DefaultName)
		if err != nil {
			return nil, err
		}
		path = p
	}

	// Spec §12.3 stores the ledger at mode 600, matching the §11 audit log.
	// Entries carry args hashes and the auth-subject fingerprint, so a
	// world-readable file hands any local account the shape of this profile's
	// traffic.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("gain: create ledger dir: %w", err)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("gain: open ledger: %w", err)
	}
	// A ledger a pre-0.1.0 gum created at 0o644 keeps that mode through
	// O_CREATE, so tighten it explicitly rather than leaving it readable for
	// the rest of its life. A chmod failure is not fatal: refusing to record
	// gain would be a worse outcome than a permission gum could not narrow.
	if cerr := f.Chmod(0o600); cerr != nil {
		lg.Warn("gain: could not tighten ledger permissions", "path", path, "err", cerr)
	}

	l := &Ledger{
		path:   path,
		file:   f,
		logger: logger,
	}

	if info, statErr := f.Stat(); statErr == nil && info.Size() == 0 {
		if writeErr := l.writeHeaderLocked(); writeErr != nil {
			_ = f.Close()
			return nil, writeErr
		}
	}

	return l, nil
}

// writeHeaderLocked writes the canonical header record. Caller must hold l.mu,
// or call it during construction before the Ledger is published to other goroutines.
func (l *Ledger) writeHeaderLocked() error {
	data, err := json.Marshal(NewHeader())
	if err != nil {
		return fmt.Errorf("gain: marshal header: %w", err)
	}
	data = append(data, '\n')
	if _, err := l.file.Write(data); err != nil {
		return fmt.Errorf("gain: write header: %w", err)
	}
	return nil
}

// Append writes a single Entry to the ledger as a JSON line.
// Append is safe for concurrent use from a single process.
// If the file size exceeds 100 MB after the write, Append rotates the file
// before returning.
func (l *Ledger) Append(e Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return errors.New("gain: ledger is closed")
	}

	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}

	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("gain: marshal entry: %w", err)
	}
	data = append(data, '\n')

	if _, err := l.file.Write(data); err != nil {
		return fmt.Errorf("gain: write entry: %w", err)
	}
	// Only track in memory when the read side is live. Otherwise the next
	// Stats call reads this entry back off disk, and holding it here too
	// would double-count it.
	if l.loaded {
		l.entries = append(l.entries, e)
	}

	info, err := l.file.Stat()
	if err == nil && info.Size() > maxLedgerSize {
		if rotErr := l.rotateLocked(); rotErr != nil {
			l.log().Warn("gain: rotate ledger failed", "path", l.path, "err", rotErr)
		}
	}

	return nil
}

// maxRotationNameProbes bounds the search for a free archive name. Rotation
// stamps the name with a whole-second timestamp, so two rotations inside one
// second collide; the search steps the suffix forward past the taken slots.
const maxRotationNameProbes = 1024

// rotateLocked renames the current ledger file, opens a new empty one,
// and writes a fresh header so the new file is spec-compliant on first byte.
// Must be called with l.mu held.
func (l *Ledger) rotateLocked() error {
	// Pick the archive name before touching the live file. A failure here
	// leaves the ledger open and appendable; failing after the Close would
	// leave l.file closed and every later Append broken.
	rotated, err := freeRotatedPath(l.path, time.Now().Unix())
	if err != nil {
		return err
	}

	// fsync before the rename so the archived file's tail is durable: Close()
	// flushes to the OS page cache but does not persist it, so a crash between
	// Close and Rename could silently drop the most recent entries.
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("sync before rotate: %w", err)
	}
	if err := l.file.Close(); err != nil {
		return fmt.Errorf("close before rotate: %w", err)
	}
	l.file = nil
	if err := os.Rename(l.path, rotated); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open new: %w", err)
	}
	l.file = f
	return l.writeHeaderLocked()
}

// rotationBase splits a ledger path into the prefix and extension that
// archive names are built from: <base>-<unix><ext>.
func rotationBase(path string) (base, ext string) {
	ext = filepath.Ext(path)
	return path[:len(path)-len(ext)], ext
}

// freeRotatedPath returns the first unused <base>-<unix><ext> archive name at
// or after ts. The caller passes the clock reading so the probe window is a
// fixed range rather than one that slides while the search runs.
func freeRotatedPath(path string, ts int64) (string, error) {
	base, ext := rotationBase(path)
	for i := 0; i < maxRotationNameProbes; i++ {
		candidate := fmt.Sprintf("%s-%d%s", base, ts+int64(i), ext)
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("gain: no free rotated ledger name near %s-%d%s", base, ts, ext)
}

// rotatedSegmentPaths returns the ledger's archived segments, oldest first.
//
// Only names whose suffix parses as an integer count. A neighbour file such
// as gain-ledger-backup.jsonl is not an archive this package wrote, and
// folding it into the read path would let an unrelated file change the
// savings figure.
func rotatedSegmentPaths(path string) []string {
	base, ext := rotationBase(path)
	matches, err := filepath.Glob(base + "-*" + ext)
	if err != nil {
		return nil
	}
	type segment struct {
		path string
		ts   int64
	}
	segments := make([]segment, 0, len(matches))
	for _, m := range matches {
		suffix := strings.TrimSuffix(strings.TrimPrefix(m, base+"-"), ext)
		ts, convErr := strconv.ParseInt(suffix, 10, 64)
		if convErr != nil {
			continue
		}
		segments = append(segments, segment{path: m, ts: ts})
	}
	sort.Slice(segments, func(i, j int) bool { return segments[i].ts < segments[j].ts })

	paths := make([]string, 0, len(segments))
	for _, seg := range segments {
		paths = append(paths, seg.path)
	}
	return paths
}

// Stats computes summary statistics over all entries currently in the ledger.
func (l *Ledger) Stats() Stats {
	l.mu.Lock()
	l.ensureLoadedLocked()
	entries := make([]Entry, len(l.entries))
	copy(entries, l.entries)
	l.mu.Unlock()

	return computeStats(entries)
}

// StatsBetween computes stats over the subset of entries whose Timestamp
// falls in [since, until]. Zero-value bounds are treated as open-ended:
// since==zero means "no lower bound", until==zero means "no upper bound".
//
// Entries without a Timestamp (older ledgers) are always included so a
// `--since` filter on a fresh process does not silently zero out
// historical evidence. Callers who need strict time-bounded counts should
// rotate the ledger first or filter the JSONL externally.
func (l *Ledger) StatsBetween(since, until time.Time) Stats {
	return l.StatsFor(Filter{Since: since, Until: until})
}

// StatsByOp aggregates stats per op_id over the subset of entries whose
// Timestamp falls in [since, until] (same open-ended semantics as
// StatsBetween). The result maps op_id → Stats for that op only. Used by
// `gum gain --by-op` (review gum-y5wb).
func (l *Ledger) StatsByOp(since, until time.Time) map[string]Stats {
	return l.StatsByOpFor(Filter{Since: since, Until: until})
}

// entryInWindow returns true when e falls in [since, until]. Entries
// without a parsed Timestamp pass through (see StatsBetween rationale).
func entryInWindow(e Entry, since, until time.Time) bool {
	if e.Timestamp == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		t, err = time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			return true
		}
	}
	if !since.IsZero() && t.Before(since) {
		return false
	}
	if !until.IsZero() && t.After(until) {
		return false
	}
	return true
}

// computeStats computes stats from a slice of entries.
func computeStats(entries []Entry) Stats {
	if len(entries) == 0 {
		return Stats{}
	}

	savings := make([]int64, len(entries))
	var total, totalIn int64
	var release, releaseInner Subtotal
	var envelope int64
	for i, e := range entries {
		s := int64(e.RawTokens - e.ShapedTokens)
		savings[i] = s
		total += s
		totalIn += int64(e.RawTokens)

		if e.BaselineMethod != BaselineFixtureReplay {
			continue
		}
		release.TokensIn += int64(e.RawTokens)
		release.TokensSaved += s
		if e.IsParallelOuter() {
			envelope += int64(e.ShapedTokens)
			continue
		}
		releaseInner.TokensIn += int64(e.RawTokens)
		releaseInner.TokensSaved += s
	}

	sort.Slice(savings, func(i, j int) bool { return savings[i] < savings[j] })

	n := len(savings)
	// Nearest-rank percentile (0-based): ceil(p/100 * n) - 1. The old
	// floor(p/100 * n) was biased one rank high — e.g. for n=2 it returned the
	// MAX as the P50. Integer ceil avoids a math import. The clamp only
	// matters for a p outside 1..99; the three callers below stay in range.
	pctIdx := func(p int) int {
		return min(max((p*n+99)/100-1, 0), n-1)
	}
	p50 := savings[pctIdx(50)]
	p95 := savings[pctIdx(95)]
	p99 := savings[pctIdx(99)]

	var aggPct float64
	if totalIn > 0 {
		aggPct = float64(total) / float64(totalIn)
	}

	return Stats{
		TotalCalls:          int64(n),
		TotalTokensIn:       totalIn,
		TotalTokensSaved:    total,
		AggregateSavingsPct: aggPct,
		MeanSavingsPerCall:  float64(total) / float64(n),
		P50:                 p50,
		P95:                 p95,
		P99:                 p99,
		Release:             release,
		ReleaseInner:        releaseInner,
		BatchEnvelopeTokens: envelope,
	}
}

// Close flushes any pending writes and closes the underlying file.
// Close is idempotent: subsequent calls after the first are no-ops.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
