// Package mcp serves a Model Context Protocol server for the vanDyke ledger
// over Streamable HTTP at POST /api/mcp.
//
// It speaks JSON-RPC 2.0 and exposes public dictionary reads (entries, words,
// persons, stats, a random slip) plus editor-level content writes (entries and
// tags). Owner-only operations such as purging, admin/account/session
// management, settings, webhooks and push APIs are never exposed. Every request
// must carry Authorization: Bearer <VANDYKE_MCP_TOKEN>; cookie sessions and
// OIDC are deliberately not accepted.
package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"vandyke.thor.edu/vandyke/internal/httpx"
	"vandyke.thor.edu/vandyke/internal/media"
	"vandyke.thor.edu/vandyke/internal/notify"
	"vandyke.thor.edu/vandyke/internal/store"
	"vandyke.thor.edu/vandyke/internal/webhook"
)

const (
	serverName       = "vandyke"
	serverVersion    = "1.0.0"
	defaultProtocol  = "2025-11-25"
	maxRequestBody   = 4 << 20
	defaultPageLimit = 20
	maxPageLimit     = store.MaxPerPage
	defaultListLimit = 100
	maxListLimit     = 500
	maxOffset        = 1_000_000
	bearerPrefix     = "Bearer "
	maxBulkEntryIDs  = 100
	auditActorName   = "mcp"
)

// supportedProtocols lists the MCP revisions the initialize handshake accepts.
var supportedProtocols = []string{
	"2024-11-05",
	"2025-03-26",
	"2025-06-18",
	"2025-11-25",
}

// Server is the MCP handler. The static bearer token maps to editor-level
// content permissions: it may edit entries and tags but never owner-only
// operations such as purge, admin management, settings or webhooks.
type Server struct {
	store         *store.Store
	token         string
	logger        *slog.Logger
	hooks         *webhook.Engine
	notifier      *notify.Notifier
	publicBaseURL string
	trustProxy    bool
}

// New builds an MCP server. An empty token disables authentication entirely:
// every request is then refused with 401, so a misconfigured deployment never
// exposes the endpoint.
func New(st *store.Store, token string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{store: st, token: strings.TrimSpace(token), logger: logger}
}

// SetDelivery attaches the process-wide webhook engine and notifier so MCP
// writes emit the same lifecycle events as the public API and admin pages. All
// arguments may be nil; publicBaseURL is the configured public origin.
func (s *Server) SetDelivery(hooks *webhook.Engine, notifier *notify.Notifier, publicBaseURL string) {
	s.hooks = hooks
	s.notifier = notifier
	s.publicBaseURL = strings.TrimRight(publicBaseURL, "/")
}

// SetTrustProxy tells the MCP server whether X-Forwarded-For may be trusted
// when recording the client IP in audit rows.
func (s *Server) SetTrustProxy(trustProxy bool) { s.trustProxy = trustProxy }

// Register wires the MCP endpoint into mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/mcp", s.Handle)
}

// Enabled reports whether a bearer token is configured.
func (s *Server) Enabled() bool { return s.token != "" }

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var rpcNullID = json.RawMessage("null")

func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(v)
}

func writeRPCError(rw http.ResponseWriter, status int, code int, message string) {
	writeJSON(rw, status, rpcResponse{
		JSONRPC: "2.0",
		ID:      rpcNullID,
		Error:   &rpcError{Code: code, Message: message},
	})
}

// Handle is the HTTP entry point for /api/mcp. Only POST is supported; GET and
// DELETE answer 405 with Allow: POST. Authentication is bearer-only and uses a
// constant-time comparison against VANDYKE_MCP_TOKEN.
func (s *Server) Handle(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		rw.Header().Set("Allow", "POST")
		writeRPCError(rw, http.StatusMethodNotAllowed, -32600, "method not allowed; use POST")
		return
	}

	if !s.authorized(r) {
		s.recordAuthFailure(r)
		rw.Header().Set("WWW-Authenticate", "Bearer")
		rw.Header().Set("Cache-Control", "no-store")
		writeRPCError(rw, http.StatusUnauthorized, -32001, "unauthorized")
		return
	}

	rw.Header().Set("Cache-Control", "no-store")

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeRPCError(rw, http.StatusBadRequest, -32700, "failed to read request body")
		return
	}
	if len(body) > maxRequestBody {
		writeRPCError(rw, http.StatusRequestEntityTooLarge, -32600, "request body too large")
		return
	}

	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		writeRPCError(rw, http.StatusBadRequest, -32600, "JSON-RPC batch requests are not supported")
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPCError(rw, http.StatusBadRequest, -32700, "parse error")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if len(id) == 0 {
			id = rpcNullID
		}
		writeJSON(rw, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC request"},
		})
		return
	}

	// JSON-RPC notifications carry no id and expect no response body.
	if len(req.ID) == 0 {
		rw.WriteHeader(http.StatusAccepted)
		return
	}

	rw.Header().Set("MCP-Protocol-Version", negotiateProtocol(req))

	ctx := context.WithValue(r.Context(), clientIPKey{}, httpx.ClientIP(r, s.trustProxy))
	ctx = context.WithValue(ctx, baseURLKey{}, httpx.BaseURL(r, s.publicBaseURL, s.trustProxy))
	ctx = context.WithValue(ctx, userAgentKey{}, truncateAuditUserAgent(r.UserAgent()))
	result, rpcErr := s.dispatch(ctx, req)
	if rpcErr != nil {
		writeJSON(rw, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr})
		return
	}
	writeJSON(rw, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return false
	}
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, bearerPrefix) {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(header, bearerPrefix))
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func supportedProtocol(version string) bool {
	for _, v := range supportedProtocols {
		if version == v {
			return true
		}
	}
	return false
}

func negotiateProtocol(req rpcRequest) string {
	if req.Method == "initialize" && len(req.Params) > 0 {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) == nil && supportedProtocol(params.ProtocolVersion) {
			return params.ProtocolVersion
		}
	}
	return defaultProtocol
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		version := defaultProtocol
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) == nil && supportedProtocol(params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    serverName,
				"version": serverVersion,
			},
			"instructions": "Read and editor-level write access to the vanDyke misspelling ledger: a public dictionary of misspellings (word), their corrections (meaning), optional attribution (person), tags, photos and stats. Read tools: list_entries, get_entry, list_words, list_persons, get_stats, random_entry. Write tools: create_entry, update_entry, delete_entries (soft delete 1-100), restore_entries (1-100), create_tag, update_tag. The bearer token grants editor-level content permissions only; owner-only operations (purge, admins, settings, webhooks, push, sessions) are not exposed. Every tool returns public dictionary data only.",
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{"tools": toolDefinitions()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call requires a tool name"}
		}
		if !toolExists(params.Name) {
			return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
		}
		result, err := s.callTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return toolErrorResult(err.Error()), nil
		}
		return toolResult(result), nil

	case "notifications/initialized", "notifications/cancelled":
		return map[string]any{}, nil

	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return map[string]any{}, nil
		}
		return nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
}

func toolErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

func toolResult(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolErrorResult("failed to encode tool result")
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": v,
	}
}

func inputSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func limitSchema(def, max int) map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     max,
		"description": fmt.Sprintf("Maximum number of items to return (default %d, max %d).", def, max),
	}
}

func offsetSchema() map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     0,
		"maximum":     maxOffset,
		"description": "Number of matching items to skip (default 0).",
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_entries",
			"description": "List, search, filter and paginate live ledger slips. Every filter combines by intersection; matches include the misspelling, correction and person. Trashed slips are never returned.",
			"inputSchema": inputSchema(map[string]any{
				"search": map[string]any{"type": "string", "description": "Full-text or partial search over word, meaning and person. Supports quoted phrases and -term exclusions."},
				"person": map[string]any{"type": "string", "description": "Exact attributed person name (case-insensitive)."},
				"tag":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Tag slugs the entry must carry; repeat to intersect."},
				"year":   map[string]any{"type": "integer", "minimum": 1000, "maximum": 9999, "description": "Only entries created in this calendar year."},
				"photo":  map[string]any{"type": "boolean", "description": "true for entries with a photo, false for entries without one."},
				"sort":   map[string]any{"type": "string", "enum": []string{"created_at", "word", "meaning", "id"}, "description": "Sort field (default created_at)."},
				"order":  map[string]any{"type": "string", "enum": []string{"asc", "desc"}, "description": "Sort direction."},
				"limit":  limitSchema(defaultPageLimit, maxPageLimit),
				"offset": offsetSchema(),
			}),
		},
		{
			"name":        "get_entry",
			"description": "Get one live ledger slip by id: misspelling, correction, person, created date and photo URL when a photo exists. A trashed or missing id is reported as not found.",
			"inputSchema": inputSchema(map[string]any{
				"id": map[string]any{"type": "integer", "minimum": 1, "description": "Entry id."},
			}, "id"),
		},
		{
			"name":        "list_words",
			"description": "List the A-Z dictionary of distinct misspellings with occurrence counts, first and last dates and the newest entry id. Optional letter filters by initial letter.",
			"inputSchema": inputSchema(map[string]any{
				"letter": map[string]any{"type": "string", "description": "Only words starting with this letter (case-insensitive)."},
				"limit":  limitSchema(defaultListLimit, maxListLimit),
				"offset": offsetSchema(),
			}),
		},
		{
			"name":        "list_persons",
			"description": "List attributed persons with their live entry counts, ordered case-insensitively. Unattributed entries are not listed.",
			"inputSchema": inputSchema(map[string]any{
				"limit":  limitSchema(defaultListLimit, maxListLimit),
				"offset": offsetSchema(),
			}),
		},
		{
			"name":        "get_stats",
			"description": "Ledger totals: total entries, unique words, first and last entry dates, entries in the last 30 days, entries with photos, counts by year and the eight busiest persons.",
			"inputSchema": inputSchema(map[string]any{}),
		},
		{
			"name":        "random_entry",
			"description": "Draw one random live ledger slip, optionally restricted to a person and to entries with or without a photo.",
			"inputSchema": inputSchema(map[string]any{
				"person": map[string]any{"type": "string", "description": "Exact attributed person name (case-insensitive)."},
				"photo":  map[string]any{"type": "boolean", "description": "true to require a photo, false to require none."},
			}),
		},
		{
			"name":        "create_entry",
			"description": "Create a new ledger slip. Word and meaning are required unless a photo is supplied; optional person attribution, tag ids and a base64-encoded JPEG/PNG/GIF/WebP photo are supported.",
			"inputSchema": inputSchema(map[string]any{
				"word":         map[string]any{"type": "string", "description": "The misspelling (at most 200 characters)."},
				"meaning":      map[string]any{"type": "string", "description": "The correction (at most 500 characters)."},
				"person":       map[string]any{"type": "string", "description": "Optional attributed person name (at most 100 characters)."},
				"tag_ids":      map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 1}, "description": "Tag ids to attach to the entry."},
				"photo_base64": map[string]any{"type": "string", "description": "Optional base64-encoded image (JPEG, PNG, GIF or WebP; at most 10 MB decoded)."},
			}),
		},
		{
			"name":        "update_entry",
			"description": "Update a live ledger slip. Only supplied fields change; tag_ids replaces the complete tag set (an empty array clears it); photo_base64 replaces the photo and remove_photo deletes it.",
			"inputSchema": inputSchema(map[string]any{
				"id":           map[string]any{"type": "integer", "minimum": 1, "description": "Entry id."},
				"word":         map[string]any{"type": "string", "description": "New misspelling."},
				"meaning":      map[string]any{"type": "string", "description": "New correction."},
				"person":       map[string]any{"type": "string", "description": "New attributed person name (empty clears it)."},
				"created_at":   map[string]any{"type": "string", "description": "New entry date in YYYY-MM-DD format."},
				"tag_ids":      map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 1}, "description": "Replacement complete set of tag ids; empty clears every tag."},
				"photo_base64": map[string]any{"type": "string", "description": "Base64-encoded replacement image (JPEG, PNG, GIF or WebP)."},
				"remove_photo": map[string]any{"type": "boolean", "description": "Remove the existing photo."},
			}, "id"),
		},
		{
			"name":        "delete_entries",
			"description": "Soft-delete 1-100 live ledger slips by moving them to the trash. Photos and tags are kept and the entries can be restored.",
			"inputSchema": inputSchema(map[string]any{
				"ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "integer", "minimum": 1},
					"minItems":    1,
					"maxItems":    maxBulkEntryIDs,
					"description": "Ids of entries to move to the trash (1-100).",
				},
			}, "ids"),
		},
		{
			"name":        "restore_entries",
			"description": "Restore 1-100 trashed ledger slips. Ids that are already live are ignored.",
			"inputSchema": inputSchema(map[string]any{
				"ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "integer", "minimum": 1},
					"minItems":    1,
					"maxItems":    maxBulkEntryIDs,
					"description": "Ids of trashed entries to restore (1-100).",
				},
			}, "ids"),
		},
		{
			"name":        "create_tag",
			"description": "Create a tag with a unique name and a #RRGGBB colour; its slug is derived from the name and is immutable.",
			"inputSchema": inputSchema(map[string]any{
				"name":  map[string]any{"type": "string", "description": "Tag name (at most 40 characters, unique case-insensitively)."},
				"color": map[string]any{"type": "string", "description": "Hex colour like #8c3b3b."},
			}, "name", "color"),
		},
		{
			"name":        "update_tag",
			"description": "Update a tag's name and/or colour. Omitted fields keep their current value; the slug never changes.",
			"inputSchema": inputSchema(map[string]any{
				"id":    map[string]any{"type": "integer", "minimum": 1, "description": "Tag id."},
				"name":  map[string]any{"type": "string", "description": "New tag name."},
				"color": map[string]any{"type": "string", "description": "New hex colour like #8c3b3b."},
			}, "id"),
		},
	}
}

func toolExists(name string) bool {
	for _, t := range toolDefinitions() {
		if t["name"] == name {
			return true
		}
	}
	return false
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	return nil
}

// decodeStrictArgs decodes write-tool arguments with unknown fields rejected so
// a caller cannot smuggle unsupported parameters past the schema.
func decodeStrictArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("invalid tool arguments: unexpected trailing data")
	}
	return nil
}

type clientIPKey struct{}
type baseURLKey struct{}
type userAgentKey struct{}

func clientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey{}).(string)
	return ip
}

func baseURLFromContext(ctx context.Context) string {
	base, _ := ctx.Value(baseURLKey{}).(string)
	return base
}

func userAgentFromContext(ctx context.Context) string {
	ua, _ := ctx.Value(userAgentKey{}).(string)
	return ua
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

func clampOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	if offset > maxOffset {
		return maxOffset
	}
	return offset
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "list_entries":
		return s.toolListEntries(ctx, rawArgs)
	case "get_entry":
		return s.toolGetEntry(ctx, rawArgs)
	case "list_words":
		return s.toolListWords(ctx, rawArgs)
	case "list_persons":
		return s.toolListPersons(ctx, rawArgs)
	case "get_stats":
		return s.toolGetStats(ctx)
	case "random_entry":
		return s.toolRandomEntry(ctx, rawArgs)
	case "create_entry":
		return s.toolCreateEntry(ctx, rawArgs)
	case "update_entry":
		return s.toolUpdateEntry(ctx, rawArgs)
	case "delete_entries":
		return s.toolDeleteEntries(ctx, rawArgs)
	case "restore_entries":
		return s.toolRestoreEntries(ctx, rawArgs)
	case "create_tag":
		return s.toolCreateTag(ctx, rawArgs)
	case "update_tag":
		return s.toolUpdateTag(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

func (s *Server) toolListEntries(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Search string   `json:"search"`
		Person string   `json:"person"`
		Tag    []string `json:"tag"`
		Year   int      `json:"year"`
		Photo  *bool    `json:"photo"`
		Sort   string   `json:"sort"`
		Order  string   `json:"order"`
		Limit  int      `json:"limit"`
		Offset int      `json:"offset"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	limit := clampLimit(args.Limit, defaultPageLimit, maxPageLimit)
	offset := clampOffset(args.Offset)

	params := store.ListParams{
		Query:    args.Search,
		Sort:     args.Sort,
		Order:    args.Order,
		Person:   args.Person,
		PerPage:  limit,
		HasPhoto: args.Photo,
		Year:     args.Year,
		Tags:     args.Tag,
	}
	page := offset/limit + 1
	skip := offset % limit
	params.Page = page

	result, err := s.store.ListEntries(ctx, params)
	if err != nil {
		s.logger.Error("mcp list_entries", "error", err)
		return nil, errors.New("failed to list entries")
	}
	entries := result.Entries
	if skip > 0 {
		if skip >= len(entries) {
			entries = entries[:0]
		} else {
			entries = entries[skip:]
		}
		if len(entries) < limit && page < result.Pages {
			params.Page = page + 1
			next, err := s.store.ListEntries(ctx, params)
			if err != nil {
				s.logger.Error("mcp list_entries", "error", err)
				return nil, errors.New("failed to list entries")
			}
			need := limit - len(entries)
			if len(next.Entries) > need {
				next.Entries = next.Entries[:need]
			}
			entries = append(entries, next.Entries...)
		}
	}
	if entries == nil {
		entries = []store.Entry{}
	}
	return map[string]any{
		"entries":       entries,
		"count":         len(entries),
		"total_matched": result.Total,
		"limit":         limit,
		"offset":        offset,
	}, nil
}

func (s *Server) toolGetEntry(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.ID < 1 {
		return nil, errors.New("id must be a positive integer")
	}
	entry, err := s.store.GetEntry(ctx, args.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("entry with id %d not found", args.ID)
	}
	if err != nil {
		s.logger.Error("mcp get_entry", "error", err, "id", args.ID)
		return nil, errors.New("failed to load entry")
	}
	return map[string]any{"entry": entry}, nil
}

type wordResult struct {
	Word          string    `json:"word"`
	Count         int       `json:"count"`
	FirstAt       time.Time `json:"first_at"`
	LastAt        time.Time `json:"last_at"`
	NewestEntryID int64     `json:"newest_entry_id"`
}

func (s *Server) toolListWords(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Letter string `json:"letter"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	limit := clampLimit(args.Limit, defaultListLimit, maxListLimit)
	offset := clampOffset(args.Offset)

	index, err := s.store.WordIndex(ctx)
	if err != nil {
		s.logger.Error("mcp list_words", "error", err)
		return nil, errors.New("failed to list words")
	}
	letter := strings.ToLower(strings.TrimSpace(args.Letter))
	matched := make([]wordResult, 0, len(index.Words))
	for _, w := range index.Words {
		if letter != "" && !strings.HasPrefix(strings.ToLower(w.Word), letter) {
			continue
		}
		matched = append(matched, wordResult{
			Word:          w.Word,
			Count:         w.Count,
			FirstAt:       w.FirstAt,
			LastAt:        w.LastAt,
			NewestEntryID: w.NewestID,
		})
	}
	total := len(matched)
	if offset >= total {
		matched = matched[:0]
	} else {
		matched = matched[offset:]
	}
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return map[string]any{
		"words":         matched,
		"count":         len(matched),
		"total_matched": total,
		"photo_only":    index.PhotoOnly,
		"limit":         limit,
		"offset":        offset,
	}, nil
}

func (s *Server) toolListPersons(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	limit := clampLimit(args.Limit, defaultListLimit, maxListLimit)
	offset := clampOffset(args.Offset)

	counts, err := s.store.PersonCounts(ctx)
	if err != nil {
		s.logger.Error("mcp list_persons", "error", err)
		return nil, errors.New("failed to list persons")
	}
	total := len(counts)
	if offset >= total {
		counts = counts[:0]
	} else {
		counts = counts[offset:]
	}
	if len(counts) > limit {
		counts = counts[:limit]
	}
	if counts == nil {
		counts = []store.PersonCount{}
	}
	return map[string]any{
		"persons":       counts,
		"count":         len(counts),
		"total_matched": total,
		"limit":         limit,
		"offset":        offset,
	}, nil
}

func (s *Server) toolGetStats(ctx context.Context) (any, error) {
	stats, err := s.store.Stats(ctx)
	if err != nil {
		s.logger.Error("mcp get_stats", "error", err)
		return nil, errors.New("failed to load stats")
	}
	if stats.ByYear == nil {
		stats.ByYear = []store.YearCount{}
	}
	if stats.TopPersons == nil {
		stats.TopPersons = []store.PersonCount{}
	}
	return stats, nil
}

func (s *Server) toolRandomEntry(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Person string `json:"person"`
		Photo  *bool  `json:"photo"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	entry, err := s.store.RandomEntry(ctx, args.Person, args.Photo)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errors.New("no entry matches the draw")
	}
	if err != nil {
		s.logger.Error("mcp random_entry", "error", err)
		return nil, errors.New("failed to draw an entry")
	}
	return map[string]any{"entry": entry}, nil
}

const maxAuditUserAgent = 256

func truncateAuditUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if len(ua) > maxAuditUserAgent {
		return ua[:maxAuditUserAgent]
	}
	return ua
}

func (s *Server) recordAudit(ctx context.Context, action, subject, detail string) {
	entityType, _, _ := strings.Cut(action, ".")
	rec := store.AuditRecord{
		ActorName:  auditActorName,
		ActorType:  "api_token",
		ActorRole:  "editor",
		AuthMethod: "bearer",
		Action:     action,
		Subject:    subject,
		Detail:     detail,
		EntityType: entityType,
		EntityID:   subject,
		Summary:    detail,
		Outcome:    "success",
		UserAgent:  userAgentFromContext(ctx),
		IP:         clientIPFromContext(ctx),
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.store.RecordAudit(ctx, rec); err != nil {
		s.logger.Error("mcp record audit", "action", action, "error", err)
	}
}

// recordAuthFailure logs a rejected MCP bearer attempt without any token
// material.
func (s *Server) recordAuthFailure(r *http.Request) {
	ua := truncateAuditUserAgent(r.UserAgent())
	if err := s.store.RecordAudit(r.Context(), store.AuditRecord{
		ActorType:  "anonymous",
		AuthMethod: "bearer",
		Action:     "mcp.auth.failure",
		EntityType: "mcp",
		Outcome:    "failure",
		Detail:     "invalid or missing bearer token",
		Summary:    "MCP authentication failed",
		UserAgent:  ua,
		IP:         httpx.ClientIP(r, s.trustProxy),
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		s.logger.Error("mcp auth failure audit", "error", err)
	}
}

func (s *Server) emitChange(ctx context.Context, change webhook.Change) {
	if s.hooks == nil {
		return
	}
	if change.BaseURL == "" {
		change.BaseURL = baseURLFromContext(ctx)
	}
	s.hooks.Emit(change)
}

func (s *Server) emitChanges(ctx context.Context, changes []webhook.Change) {
	if s.hooks == nil || len(changes) == 0 {
		return
	}
	base := baseURLFromContext(ctx)
	for i := range changes {
		if changes[i].BaseURL == "" {
			changes[i].BaseURL = base
		}
	}
	s.hooks.EmitBatch(changes)
}

// decodePhotoArg validates and derives a base64-encoded image argument using
// the same pipeline as uploaded photos.
func decodePhotoArg(encoded string) (*store.Photo, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("photo_base64 must be valid base64")
	}
	photo, err := store.NewPhoto(data)
	if err != nil {
		return nil, err
	}
	if err := media.Derive(photo); err != nil {
		return nil, err
	}
	return photo, nil
}

func validateTagIDs(ids []int64) error {
	for _, id := range ids {
		if id < 1 {
			return errors.New("tag_ids must contain positive integers")
		}
	}
	return nil
}

func validateBulkIDs(ids []int64) error {
	if len(ids) < 1 || len(ids) > maxBulkEntryIDs {
		return fmt.Errorf("ids must contain between 1 and %d entries", maxBulkEntryIDs)
	}
	for _, id := range ids {
		if id < 1 {
			return errors.New("ids must contain positive integers")
		}
	}
	return nil
}

func normalizedTags(tags []store.Tag) []store.Tag {
	if tags == nil {
		return []store.Tag{}
	}
	return tags
}

func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

// entryFieldChanges mirrors the admin webhook diff and audit field list.
func entryFieldChanges(previous, updated store.Entry) (map[string]webhook.FieldChange, []string) {
	changes := make(map[string]webhook.FieldChange)
	if previous.Word != updated.Word {
		changes["word"] = webhook.FieldChange{From: previous.Word, To: updated.Word}
	}
	if previous.Meaning != updated.Meaning {
		changes["meaning"] = webhook.FieldChange{From: previous.Meaning, To: updated.Meaning}
	}
	if previous.Person != updated.Person {
		changes["person"] = webhook.FieldChange{From: previous.Person, To: updated.Person}
	}
	if !previous.CreatedAt.Equal(updated.CreatedAt) {
		changes["created_at"] = webhook.FieldChange{
			From: previous.CreatedAt.UTC().Format(time.RFC3339),
			To:   updated.CreatedAt.UTC().Format(time.RFC3339),
		}
	}
	if previous.PhotoSHA256 != updated.PhotoSHA256 {
		changes["photo"] = webhook.FieldChange{
			From: photoHash(previous.PhotoSHA256),
			To:   photoHash(updated.PhotoSHA256),
		}
	}
	changed := make([]string, 0, len(changes))
	for _, field := range []string{"word", "meaning", "person", "created_at", "photo"} {
		if _, ok := changes[field]; ok {
			changed = append(changed, field)
		}
	}
	return changes, changed
}

func photoHash(sum string) any {
	if len(sum) < 12 {
		return nil
	}
	return sum[:12]
}

func (s *Server) toolCreateEntry(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Word        string  `json:"word"`
		Meaning     string  `json:"meaning"`
		Person      string  `json:"person"`
		TagIDs      []int64 `json:"tag_ids"`
		PhotoBase64 *string `json:"photo_base64"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if err := validateTagIDs(args.TagIDs); err != nil {
		return nil, err
	}
	var photo *store.Photo
	if args.PhotoBase64 != nil {
		decoded, err := decodePhotoArg(*args.PhotoBase64)
		if err != nil {
			return nil, err
		}
		photo = decoded
	}
	entry, err := s.store.CreateEntry(ctx, args.Word, args.Meaning, args.Person, photo)
	if errors.Is(err, store.ErrDuplicate) {
		return nil, errors.New("an entry with that word and correction already exists")
	}
	if err != nil {
		if isStoreValidationError(err) {
			return nil, err
		}
		s.logger.Error("mcp create_entry", "error", err)
		return nil, errors.New("failed to create entry")
	}
	if len(args.TagIDs) > 0 {
		if err := s.store.SetEntryTags(ctx, entry.ID, args.TagIDs); err != nil {
			s.logger.Error("mcp create_entry set tags", "error", err, "id", entry.ID)
			return nil, errors.New("failed to assign entry tags")
		}
	}
	tags, err := s.store.EntryTags(ctx, entry.ID)
	if err != nil {
		s.logger.Error("mcp create_entry tags", "error", err, "id", entry.ID)
		return nil, errors.New("failed to load entry tags")
	}
	s.recordAudit(ctx, "entry.create", strconv.FormatInt(entry.ID, 10), "word="+entry.Word)
	s.emitChange(ctx, webhook.Change{Event: webhook.EventEntryCreated, Entry: entry})
	if s.notifier != nil {
		s.notifier.EntryCreated(ctx, entry, baseURLFromContext(ctx))
	}
	return map[string]any{"entry": entry, "tags": normalizedTags(tags)}, nil
}

// isStoreValidationError reports whether err is a user-input validation error
// rather than an internal database failure.
func isStoreValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range []string{
		"word is required", "meaning is required", "word must be at most",
		"meaning must be at most", "person must be at most", "choose either a new photo",
		"photo is empty", "photo must be", "name is required", "name must be",
		"name must contain", "colour must be", "tag with that name",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (s *Server) toolUpdateEntry(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID          int64    `json:"id"`
		Word        *string  `json:"word"`
		Meaning     *string  `json:"meaning"`
		Person      *string  `json:"person"`
		CreatedAt   *string  `json:"created_at"`
		TagIDs      *[]int64 `json:"tag_ids"`
		PhotoBase64 *string  `json:"photo_base64"`
		RemovePhoto *bool    `json:"remove_photo"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.ID < 1 {
		return nil, errors.New("id must be a positive integer")
	}
	if args.TagIDs != nil {
		if err := validateTagIDs(*args.TagIDs); err != nil {
			return nil, err
		}
	}
	if args.Word == nil && args.Meaning == nil && args.Person == nil && args.CreatedAt == nil &&
		args.TagIDs == nil && args.PhotoBase64 == nil && args.RemovePhoto == nil {
		return nil, errors.New("no fields to update")
	}

	entry, err := s.store.GetEntry(ctx, args.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("entry with id %d not found", args.ID)
	}
	if err != nil {
		s.logger.Error("mcp update_entry load", "error", err, "id", args.ID)
		return nil, errors.New("failed to load entry")
	}

	update := store.EntryUpdate{
		ID:        args.ID,
		Word:      entry.Word,
		Meaning:   entry.Meaning,
		Person:    entry.Person,
		CreatedAt: entry.CreatedAt,
	}
	if args.Word != nil {
		update.Word = *args.Word
	}
	if args.Meaning != nil {
		update.Meaning = *args.Meaning
	}
	if args.Person != nil {
		update.Person = *args.Person
	}
	if args.CreatedAt != nil {
		parsed, parseErr := time.Parse("2006-01-02", strings.TrimSpace(*args.CreatedAt))
		if parseErr != nil {
			return nil, errors.New("created_at must be a date in YYYY-MM-DD format")
		}
		update.CreatedAt = time.Date(parsed.Year(), parsed.Month(), parsed.Day(),
			entry.CreatedAt.Hour(), entry.CreatedAt.Minute(), entry.CreatedAt.Second(),
			entry.CreatedAt.Nanosecond(), time.UTC)
	}
	removePhoto := args.RemovePhoto != nil && *args.RemovePhoto
	if args.PhotoBase64 != nil && removePhoto {
		return nil, errors.New("choose either a new photo or remove the existing one")
	}
	if args.PhotoBase64 != nil {
		photo, err := decodePhotoArg(*args.PhotoBase64)
		if err != nil {
			return nil, err
		}
		update.Photo = photo
	}
	update.RemovePhoto = removePhoto

	previous, updated, err := s.store.UpdateEntry(ctx, update)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, fmt.Errorf("entry with id %d not found", args.ID)
	case errors.Is(err, store.ErrDuplicate):
		return nil, errors.New("an entry with that word and correction already exists")
	case err != nil && isStoreValidationError(err):
		return nil, err
	case err != nil:
		s.logger.Error("mcp update_entry", "error", err, "id", args.ID)
		return nil, errors.New("failed to update entry")
	}

	if args.TagIDs != nil {
		if err := s.store.SetEntryTags(ctx, args.ID, *args.TagIDs); err != nil {
			s.logger.Error("mcp update_entry set tags", "error", err, "id", args.ID)
			return nil, errors.New("failed to assign entry tags")
		}
	}
	tags, err := s.store.EntryTags(ctx, args.ID)
	if err != nil {
		s.logger.Error("mcp update_entry tags", "error", err, "id", args.ID)
		return nil, errors.New("failed to load entry tags")
	}
	slugs := make([]string, 0, len(tags))
	for _, tag := range tags {
		slugs = append(slugs, tag.Slug)
	}
	sort.Strings(slugs)

	changes, changed := entryFieldChanges(previous, updated)
	if len(changes) > 0 {
		s.emitChange(ctx, webhook.Change{
			Event:   webhook.EventEntryUpdated,
			Entry:   updated,
			Changes: changes,
		})
	}
	detail := "no field changed"
	if len(changed) > 0 {
		detail = "changed: " + strings.Join(changed, ",")
	}
	s.recordAudit(ctx, "entry.update", strconv.FormatInt(args.ID, 10), detail)
	s.recordAudit(ctx, "entry.tags", strconv.FormatInt(args.ID, 10), "tags="+strings.Join(slugs, ","))
	return map[string]any{"entry": updated, "tags": normalizedTags(tags)}, nil
}

func (s *Server) toolDeleteEntries(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		IDs []int64 `json:"ids"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if err := validateBulkIDs(args.IDs); err != nil {
		return nil, err
	}
	removed, err := s.store.SoftDeleteEntries(ctx, args.IDs)
	if err != nil {
		s.logger.Error("mcp delete_entries", "error", err)
		return nil, errors.New("failed to delete entries")
	}
	if removed == nil {
		removed = []store.Entry{}
	}
	s.recordAudit(ctx, "entry.delete", joinIDs(args.IDs), fmt.Sprintf("count=%d", len(removed)))
	s.emitChanges(ctx, webhook.ChangesFor(webhook.EventEntryDeleted, removed, baseURLFromContext(ctx)))
	return map[string]any{"deleted": removed, "count": len(removed)}, nil
}

func (s *Server) toolRestoreEntries(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		IDs []int64 `json:"ids"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if err := validateBulkIDs(args.IDs); err != nil {
		return nil, err
	}
	restored, err := s.store.RestoreEntries(ctx, args.IDs)
	if err != nil {
		s.logger.Error("mcp restore_entries", "error", err)
		return nil, errors.New("failed to restore entries")
	}
	if restored == nil {
		restored = []store.Entry{}
	}
	s.recordAudit(ctx, "entry.restore", joinIDs(args.IDs), fmt.Sprintf("count=%d", len(restored)))
	s.emitChanges(ctx, webhook.ChangesFor(webhook.EventEntryRestored, restored, baseURLFromContext(ctx)))
	return map[string]any{"restored": restored, "count": len(restored)}, nil
}

func (s *Server) toolCreateTag(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	created, err := s.store.CreateTag(ctx, args.Name, args.Color)
	switch {
	case errors.Is(err, store.ErrTagExists), err != nil && isStoreValidationError(err):
		return nil, err
	case err != nil:
		s.logger.Error("mcp create_tag", "error", err)
		return nil, errors.New("failed to create tag")
	}
	s.recordAudit(ctx, "tag.create", strconv.FormatInt(created.ID, 10), "name="+created.Name)
	return map[string]any{"tag": created}, nil
}

func (s *Server) toolUpdateTag(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID    int64   `json:"id"`
		Name  *string `json:"name"`
		Color *string `json:"color"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.ID < 1 {
		return nil, errors.New("id must be a positive integer")
	}
	if args.Name == nil && args.Color == nil {
		return nil, errors.New("no fields to update")
	}
	existing, err := s.store.GetTag(ctx, args.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("tag with id %d not found", args.ID)
	}
	if err != nil {
		s.logger.Error("mcp update_tag load", "error", err, "id", args.ID)
		return nil, errors.New("failed to load tag")
	}
	name := existing.Name
	color := existing.Color
	if args.Name != nil {
		name = *args.Name
	}
	if args.Color != nil {
		color = *args.Color
	}
	updated, err := s.store.UpdateTag(ctx, args.ID, name, color)
	switch {
	case errors.Is(err, store.ErrTagExists), err != nil && isStoreValidationError(err):
		return nil, err
	case errors.Is(err, store.ErrNotFound):
		return nil, fmt.Errorf("tag with id %d not found", args.ID)
	case err != nil:
		s.logger.Error("mcp update_tag", "error", err, "id", args.ID)
		return nil, errors.New("failed to update tag")
	}
	subject := strconv.FormatInt(args.ID, 10)
	if existing.Name != updated.Name {
		s.recordAudit(ctx, "tag.rename", subject, fmt.Sprintf("old=%s new=%s", existing.Name, updated.Name))
	}
	if existing.Color != updated.Color {
		s.recordAudit(ctx, "tag.color", subject, fmt.Sprintf("old=%s new=%s", existing.Color, updated.Color))
	}
	return map[string]any{"tag": updated}, nil
}
