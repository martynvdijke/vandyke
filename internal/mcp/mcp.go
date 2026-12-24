// Package mcp serves a read-only Model Context Protocol server for the
// vanDyke ledger over Streamable HTTP at POST /api/mcp.
//
// It speaks JSON-RPC 2.0 and exposes only public dictionary data (entries,
// words, persons, stats, a random slip). It never touches admin accounts,
// sessions, tokens, audit records or settings. Every request must carry
// Authorization: Bearer <VANDYKE_MCP_TOKEN>; cookie sessions and OIDC are
// deliberately not accepted.
package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"vandyke.thor.edu/vandyke/internal/store"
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
)

// supportedProtocols lists the MCP revisions the initialize handshake accepts.
var supportedProtocols = []string{
	"2024-11-05",
	"2025-03-26",
	"2025-06-18",
	"2025-11-25",
}

// Server is the read-only MCP handler.
type Server struct {
	store  *store.Store
	token  string
	logger *slog.Logger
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

	result, rpcErr := s.dispatch(r.Context(), req)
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
			"instructions": "Read-only access to the vanDyke misspelling ledger: a public dictionary of misspellings (word), their corrections (meaning), optional attribution (person), tags, photos and stats. Use list_entries to browse or search slips, get_entry for one slip by id, list_words for the A-Z word index, list_persons for attributed names, get_stats for ledger totals, and random_entry for a random slip. Every tool returns public dictionary data only.",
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
