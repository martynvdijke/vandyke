package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"vandyke.thor.edu/vandyke/internal/store"
)

const testToken = "test-mcp-token-123"

type testFixture struct {
	server *Server
	store  *store.Store
	mux    *http.ServeMux
}

func newFixture(t *testing.T) *testFixture {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := New(st, testToken, discardLogger())
	mux := http.NewServeMux()
	srv.Register(mux)

	if _, err := st.CreateEntry(t.Context(), "zzqwerty", "zz correction", "Ada Lovelace", nil); err != nil {
		t.Fatalf("create entry: %v", err)
	}
	if _, err := st.CreateEntry(t.Context(), "zzplugh", "another correction", "Grace Hopper", nil); err != nil {
		t.Fatalf("create entry: %v", err)
	}
	if _, err := st.CreateFirstAdmin(context.Background(), "superadmin", "not-a-real-hash"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	return &testFixture{server: srv, store: st, mux: mux}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func postRaw(t *testing.T, mux http.Handler, method, body, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func postJSON(t *testing.T, mux http.Handler, payload any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return postRaw(t, mux, "POST", string(b), "Bearer "+testToken)
}

type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON-RPC envelope (%q): %v", rec.Body.String(), err)
	}
	return env
}

func callTool(t *testing.T, mux http.Handler, name string, args any) (map[string]any, bool, string) {
	t.Helper()
	rec := postJSON(t, mux, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tool %s: expected 200, got %d: %s", name, rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("tool %s: unexpected RPC error %+v", name, env.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("tool %s: invalid result: %v", name, err)
	}
	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	return result.StructuredContent, result.IsError, text
}

func mapSlice(t *testing.T, v any) []map[string]any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", v)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected object item, got %T", item)
		}
		out = append(out, m)
	}
	return out
}

func num(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return -1
}

func TestMCP_AuthAndMethod(t *testing.T) {
	fx := newFixture(t)

	// Non-POST methods answer 405 with Allow: POST.
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		rec := postRaw(t, fx.mux, method, "", "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: expected 405, got %d", method, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "POST" {
			t.Errorf("%s: expected Allow: POST, got %q", method, got)
		}
	}

	// Missing, malformed, wrong and non-bearer credentials are refused.
	for _, auth := range []string{"", "Bearer ", "Bearer wrong", "Basic " + testToken, testToken, "bearer " + testToken} {
		req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		// A browser cookie must never authenticate the MCP endpoint.
		req.AddCookie(&http.Cookie{Name: "vandyke_admin", Value: "stolen-session"})
		rec := httptest.NewRecorder()
		fx.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("auth %q: expected 401, got %d", auth, rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("auth %q: expected WWW-Authenticate: Bearer, got %q", auth, got)
		}
		if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32001 {
			t.Errorf("auth %q: expected JSON-RPC -32001, got %+v", auth, env.Error)
		}
	}

	// An unconfigured token disables the endpoint even for matching empty headers.
	disabled := New(fx.store, "", nil)
	mux := http.NewServeMux()
	disabled.Register(mux)
	if rec := postRaw(t, mux, http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Bearer "+testToken); rec.Code != http.StatusUnauthorized {
		t.Errorf("disabled token: expected 401, got %d", rec.Code)
	}
	if rec := postRaw(t, mux, http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Bearer "); rec.Code != http.StatusUnauthorized {
		t.Errorf("disabled token with empty bearer: expected 401, got %d", rec.Code)
	}
	if disabled.Enabled() {
		t.Error("disabled server should report Enabled() == false")
	}
	if !fx.server.Enabled() {
		t.Error("configured server should report Enabled() == true")
	}

	// A valid bearer token is accepted.
	rec := postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Bearer "+testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCP_Lifecycle(t *testing.T) {
	fx := newFixture(t)

	for _, want := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		rec := postJSON(t, fx.mux, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": want,
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("initialize %s: expected 200, got %d", want, rec.Code)
		}
		if got := rec.Header().Get("MCP-Protocol-Version"); got != want {
			t.Errorf("initialize %s: MCP-Protocol-Version = %q", want, got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("initialize %s: Cache-Control = %q", want, got)
		}
		env := decodeEnvelope(t, rec)
		if env.Error != nil {
			t.Fatalf("initialize %s: RPC error %+v", want, env.Error)
		}
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools map[string]any `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(env.Result, &init); err != nil {
			t.Fatalf("decode initialize %s: %v", want, err)
		}
		if init.ProtocolVersion != want {
			t.Errorf("negotiated protocol = %q, want %q", init.ProtocolVersion, want)
		}
		if init.ServerInfo.Name != "vandyke" || init.ServerInfo.Version != "1.0.0" {
			t.Errorf("serverInfo = %+v", init.ServerInfo)
		}
		if init.Capabilities.Tools == nil || init.Capabilities.Tools["listChanged"] != false {
			t.Errorf("tools capability = %+v", init.Capabilities.Tools)
		}
		if init.Instructions == "" {
			t.Error("expected non-empty instructions")
		}
	}

	// Unknown protocol versions fall back to the newest supported revision.
	rec := postJSON(t, fx.mux, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2099-01-01"},
	})
	if got := rec.Header().Get("MCP-Protocol-Version"); got != "2025-11-25" {
		t.Errorf("unknown protocol: MCP-Protocol-Version = %q, want 2025-11-25", got)
	}

	// Notifications carry no id: 202 with an empty body.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "Bearer "+testToken)
	if rec.Code != http.StatusAccepted {
		t.Errorf("notification: expected 202, got %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("notification: expected empty body, got %q", rec.Body.String())
	}

	// ping returns an empty object.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, "Bearer "+testToken)
	env := decodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("ping RPC error: %+v", env.Error)
	}
	if strings.TrimSpace(string(env.Result)) != "{}" {
		t.Errorf("ping result = %s, want {}", env.Result)
	}

	// tools/list advertises the read-only tool set.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, "Bearer "+testToken)
	env = decodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", env.Error)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("tool %s schema type = %v, want object", tool.Name, tool.InputSchema["type"])
		}
	}
	for _, want := range []string{"list_entries", "get_entry", "list_words", "list_persons", "get_stats", "random_entry"} {
		if !names[want] {
			t.Errorf("tools/list missing %s", want)
		}
	}
}

func TestMCP_Tools(t *testing.T) {
	fx := newFixture(t)

	// list_entries: search, person, pagination and offset handling.
	out, isErr, text := callTool(t, fx.mux, "list_entries", map[string]any{"search": "zzqwerty"})
	if isErr {
		t.Fatalf("list_entries error: %s", text)
	}
	entries := mapSlice(t, out["entries"])
	if len(entries) != 1 || entries[0]["word"] != "zzqwerty" || entries[0]["person"] != "Ada Lovelace" {
		t.Fatalf("unexpected search result: %+v", out)
	}
	if num(out["total_matched"]) != 1 {
		t.Errorf("total_matched = %v, want 1", out["total_matched"])
	}

	out, isErr, text = callTool(t, fx.mux, "list_entries", map[string]any{"person": "Grace Hopper"})
	if isErr {
		t.Fatalf("list_entries person error: %s", text)
	}
	entries = mapSlice(t, out["entries"])
	if len(entries) != 1 || entries[0]["word"] != "zzplugh" {
		t.Errorf("unexpected person filter result: %+v", entries)
	}

	// Default page and offset slicing.
	out, _, _ = callTool(t, fx.mux, "list_entries", map[string]any{"limit": 5, "offset": 2})
	entries = mapSlice(t, out["entries"])
	if len(entries) != 5 {
		t.Errorf("expected 5 entries with limit=5 offset=2, got %d", len(entries))
	}

	// Limit is clamped to the store maximum.
	out, _, _ = callTool(t, fx.mux, "list_entries", map[string]any{"limit": 100000})
	if num(out["limit"]) != store.MaxPerPage {
		t.Errorf("limit = %v, want clamped %d", out["limit"], store.MaxPerPage)
	}
	totalEntries := num(out["total_matched"])
	wantEntries := totalEntries
	if wantEntries > store.MaxPerPage {
		wantEntries = store.MaxPerPage
	}
	if got := len(mapSlice(t, out["entries"])); got != wantEntries {
		t.Errorf("expected %d entries, got %d", wantEntries, got)
	}

	// Year filter with no future matches returns an empty list, not an error.
	out, isErr, text = callTool(t, fx.mux, "list_entries", map[string]any{"year": 1900})
	if isErr {
		t.Fatalf("year filter error: %s", text)
	}
	if got := len(mapSlice(t, out["entries"])); got != 0 {
		t.Errorf("expected 0 entries for year 1900, got %d", got)
	}

	// get_entry: found and not found.
	firstID := num(entries[0]["id"])
	if firstID > 0 {
		out, isErr, text = callTool(t, fx.mux, "get_entry", map[string]any{"id": firstID})
		if isErr {
			t.Fatalf("get_entry error: %s", text)
		}
		entry := out["entry"].(map[string]any)
		if int(num(entry["id"])) != firstID {
			t.Errorf("get_entry id = %v, want %d", entry["id"], firstID)
		}
	}
	if _, isErr, text := callTool(t, fx.mux, "get_entry", map[string]any{"id": 999999}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("missing entry: expected tool error, isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "get_entry", map[string]any{}); !isErr || !strings.Contains(text, "positive") {
		t.Errorf("missing id: expected tool error, isErr=%v text=%q", isErr, text)
	}

	// list_words: letter filter and pagination.
	out, isErr, text = callTool(t, fx.mux, "list_words", map[string]any{"letter": "z"})
	if isErr {
		t.Fatalf("list_words error: %s", text)
	}
	words := mapSlice(t, out["words"])
	if len(words) < 2 {
		t.Errorf("expected at least 2 z-words, got %d", len(words))
	}
	for _, w := range words {
		if !strings.HasPrefix(strings.ToLower(w["word"].(string)), "z") {
			t.Errorf("letter filter leaked %v", w["word"])
		}
	}
	if num(out["total_matched"]) < 2 {
		t.Errorf("total_matched = %v", out["total_matched"])
	}
	out, _, _ = callTool(t, fx.mux, "list_words", map[string]any{"limit": 1, "offset": 1})
	if got := len(mapSlice(t, out["words"])); got != 1 {
		t.Errorf("list_words limit/offset: expected 1 word, got %d", got)
	}

	// list_persons includes the attributed names.
	out, isErr, text = callTool(t, fx.mux, "list_persons", map[string]any{})
	if isErr {
		t.Fatalf("list_persons error: %s", text)
	}
	persons := mapSlice(t, out["persons"])
	found := map[string]bool{}
	for _, p := range persons {
		found[p["person"].(string)] = true
	}
	if !found["Ada Lovelace"] || !found["Grace Hopper"] {
		t.Errorf("list_persons missing attributed names: %+v", found)
	}

	// get_stats reflects seeded plus created entries.
	out, isErr, text = callTool(t, fx.mux, "get_stats", map[string]any{})
	if isErr {
		t.Fatalf("get_stats error: %s", text)
	}
	if num(out["total_entries"]) < 80 {
		t.Errorf("total_entries = %v, want >= 80", out["total_entries"])
	}
	if _, ok := out["by_year"].([]any); !ok {
		t.Errorf("by_year should be an array, got %T", out["by_year"])
	}

	// random_entry returns a live entry and honours the person filter.
	out, isErr, text = callTool(t, fx.mux, "random_entry", map[string]any{"person": "Ada Lovelace"})
	if isErr {
		t.Fatalf("random_entry error: %s", text)
	}
	randomEntry := out["entry"].(map[string]any)
	if randomEntry["word"] != "zzqwerty" {
		t.Errorf("random_entry returned %v, want zzqwerty", randomEntry["word"])
	}
	if _, isErr, _ := callTool(t, fx.mux, "random_entry", map[string]any{"person": "Nobody Here"}); !isErr {
		t.Error("random_entry for unknown person should be a tool error")
	}

	// No admin or secret material may appear in any tool output.
	for _, result := range []string{text, strings.TrimSpace(text)} {
		if strings.Contains(result, "superadmin") || strings.Contains(result, "not-a-real-hash") {
			t.Errorf("admin data leaked in tool output: %q", result)
		}
	}
	allText := ""
	for _, name := range []string{"list_entries", "list_words", "list_persons", "get_stats"} {
		_, _, txt := callTool(t, fx.mux, name, map[string]any{})
		allText += txt
	}
	for _, forbidden := range []string{"superadmin", "not-a-real-hash", "csrf", "password", "session"} {
		if strings.Contains(strings.ToLower(allText), forbidden) {
			t.Errorf("tool output contains forbidden admin/secret marker %q", forbidden)
		}
	}
}

func TestMCP_Errors(t *testing.T) {
	fx := newFixture(t)

	// Malformed JSON.
	rec := postRaw(t, fx.mux, http.MethodPost, `{not-json`, "Bearer "+testToken)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: expected 400, got %d", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32700 {
		t.Errorf("malformed JSON: expected -32700, got %+v", env.Error)
	}

	// Invalid jsonrpc version.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, "Bearer "+testToken)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid version: expected 400, got %d", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32600 {
		t.Errorf("invalid version: expected -32600, got %+v", env.Error)
	}

	// Batches are rejected.
	rec = postRaw(t, fx.mux, http.MethodPost, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "Bearer "+testToken)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("batch: expected 400, got %d", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32600 {
		t.Errorf("batch: expected -32600, got %+v", env.Error)
	}

	// Unknown method and unknown tool.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"does/not/exist"}`, "Bearer "+testToken)
	if rec.Code != http.StatusOK {
		t.Errorf("unknown method: expected 200, got %d", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32601 {
		t.Errorf("unknown method: expected -32601, got %+v", env.Error)
	}
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`, "Bearer "+testToken)
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32602 {
		t.Errorf("unknown tool: expected -32602, got %+v", env.Error)
	}

	// Malformed tool arguments become an isError result, not an RPC error.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_entries","arguments":"bad"}}`, "Bearer "+testToken)
	env := decodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("invalid arguments should be tool error, got RPC error %+v", env.Error)
	}
	var toolErr struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(env.Result, &toolErr); err != nil {
		t.Fatalf("decode tool error: %v", err)
	}
	if !toolErr.IsError || len(toolErr.Content) == 0 || !strings.Contains(toolErr.Content[0].Text, "invalid tool arguments") {
		t.Errorf("expected tool error for invalid arguments, got %+v", toolErr)
	}

	// Missing tool name in tools/call is an invalid params error.
	rec = postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{}}`, "Bearer "+testToken)
	if env := decodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32602 {
		t.Errorf("missing tool name: expected -32602, got %+v", env.Error)
	}

	// Bodies over 4 MiB are refused with 413.
	oversized := bytes.Repeat([]byte("a"), maxRequestBody+16)
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", bytes.NewReader(oversized))
	req.Header.Set("Authorization", "Bearer "+testToken)
	bigRec := httptest.NewRecorder()
	fx.mux.ServeHTTP(bigRec, req)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: expected 413, got %d", bigRec.Code)
	}
	if env := decodeEnvelope(t, bigRec); env.Error == nil || env.Error.Message == "" {
		t.Errorf("oversized body: expected JSON-RPC error, got %s", bigRec.Body.String())
	}
}
