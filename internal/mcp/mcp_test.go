package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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

func makePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: 180, G: 60, B: 60, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func auditActions(t *testing.T, st *store.Store, action string) []store.AuditEntry {
	t.Helper()
	page, err := st.ListAudit(t.Context(), store.AuditFilter{Action: action, PerPage: 200})
	if err != nil {
		t.Fatalf("ListAudit %s: %v", action, err)
	}
	return page.Entries
}

func TestMCP_WriteToolsListedAndScoped(t *testing.T) {
	fx := newFixture(t)
	rec := postRaw(t, fx.mux, http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "Bearer "+testToken)
	env := decodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", env.Error)
	}
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{
		"list_entries", "get_entry", "list_words", "list_persons", "get_stats", "random_entry",
		"create_entry", "update_entry", "delete_entries", "restore_entries", "create_tag", "update_tag",
	} {
		if !names[want] {
			t.Errorf("tools/list missing %s", want)
		}
	}
	for _, forbidden := range []string{
		"purge_entries", "purge", "delete_tag", "create_admin", "update_admin", "delete_admin",
		"update_settings", "create_webhook", "update_webhook", "delete_webhook", "create_token",
		"delete_session", "push_device", "import", "export",
	} {
		if names[forbidden] {
			t.Errorf("tools/list must not expose owner/privileged tool %s", forbidden)
		}
	}
	if len(list.Tools) != 12 {
		t.Errorf("tools/list count = %d, want 12", len(list.Tools))
	}

	// Every write tool requires the bearer token; cookies never authenticate.
	for _, name := range []string{"create_entry", "update_entry", "delete_entries", "restore_entries", "create_tag", "update_tag"} {
		body := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": map[string]any{}},
		}
		b, _ := json.Marshal(body)
		rec := postRaw(t, fx.mux, http.MethodPost, string(b), "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without token: expected 401, got %d", name, rec.Code)
		}
	}
}

func TestMCP_CreateEntry(t *testing.T) {
	fx := newFixture(t)
	tags, err := fx.store.ListTags(t.Context())
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}
	if len(tags) < 2 {
		t.Fatalf("expected seeded tags, got %d", len(tags))
	}
	tagA, tagB := tags[0].ID, tags[1].ID

	// Success with tags and a photo.
	photoB64 := base64.StdEncoding.EncodeToString(makePNG(t))
	out, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{
		"word": "recieve", "meaning": "receive", "person": "Alice",
		"tag_ids": []int64{tagA, tagB}, "photo_base64": photoB64,
	})
	if isErr {
		t.Fatalf("create_entry error: %s", text)
	}
	entry := out["entry"].(map[string]any)
	id := num(entry["id"])
	if id <= 0 || entry["word"] != "recieve" || entry["meaning"] != "receive" || entry["person"] != "Alice" {
		t.Fatalf("unexpected created entry: %+v", entry)
	}
	if entry["photo_url"] == "" || entry["photo_url"] == nil {
		t.Errorf("expected photo_url on created entry: %+v", entry)
	}
	if got := len(mapSlice(t, out["tags"])); got != 2 {
		t.Errorf("created entry tags = %d, want 2", got)
	}
	// Store persisted entry, photo and tags.
	stored, err := fx.store.GetEntry(t.Context(), int64(id))
	if err != nil || stored.Word != "recieve" || stored.PhotoURL == "" {
		t.Fatalf("stored entry = %+v, %v", stored, err)
	}
	entryTags, err := fx.store.EntryTags(t.Context(), int64(id))
	if err != nil || len(entryTags) != 2 {
		t.Fatalf("stored tags = %+v, %v", entryTags, err)
	}
	// Audit row written as mcp actor.
	audits := auditActions(t, fx.store, "entry.create")
	foundAudit := false
	for _, a := range audits {
		if a.Subject == strconv.FormatInt(int64(id), 10) && a.ActorName == "mcp" && a.Detail == "word=recieve" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Errorf("missing entry.create audit row for id %d: %+v", id, audits)
	}

	// Missing word/meaning validation.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "only"}); !isErr || !strings.Contains(text, "meaning is required") {
		t.Errorf("missing meaning: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "  ", "meaning": "x"}); !isErr || !strings.Contains(text, "word is required") {
		t.Errorf("missing word: isErr=%v text=%q", isErr, text)
	}
	// Duplicate rejected.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "recieve", "meaning": "receive"}); !isErr || !strings.Contains(strings.ToLower(text), "already exists") {
		t.Errorf("duplicate: isErr=%v text=%q", isErr, text)
	}
	// Too-long fields rejected.
	longWord := strings.Repeat("a", store.MaxWordLen+1)
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": longWord, "meaning": "x"}); !isErr || !strings.Contains(text, "word must be at most") {
		t.Errorf("long word: isErr=%v text=%q", isErr, text)
	}
	longPerson := strings.Repeat("p", store.MaxPersonLen+1)
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "w", "meaning": "m", "person": longPerson}); !isErr || !strings.Contains(text, "person must be at most") {
		t.Errorf("long person: isErr=%v text=%q", isErr, text)
	}
	// Bad tag ids rejected before write.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "w2", "meaning": "m2", "tag_ids": []int64{0}}); !isErr || !strings.Contains(text, "positive") {
		t.Errorf("invalid tag id: isErr=%v text=%q", isErr, text)
	}
	// Bad photo base64 and non-image bytes rejected.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "w3", "meaning": "m3", "photo_base64": "not-base64!!!"}); !isErr || !strings.Contains(text, "base64") {
		t.Errorf("bad base64: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "w4", "meaning": "m4", "photo_base64": base64.StdEncoding.EncodeToString([]byte("not an image"))}); !isErr || !strings.Contains(text, "JPEG") {
		t.Errorf("non-image: isErr=%v text=%q", isErr, text)
	}
	// Strict arguments: unknown field and wrong type become tool errors.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": "w5", "meaning": "m5", "owner": true}); !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("unknown arg: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{"word": 42, "meaning": "m"}); !isErr || !strings.Contains(text, "invalid tool arguments") {
		t.Errorf("wrong type: isErr=%v text=%q", isErr, text)
	}
	// Nothing from failed attempts was persisted.
	out, isErr, text = callTool(t, fx.mux, "list_entries", map[string]any{"search": "w2"})
	if isErr {
		t.Fatalf("list_entries search: %s", text)
	}
	if got := len(mapSlice(t, out["entries"])); got != 0 {
		t.Errorf("failed create persisted %d entries", got)
	}
}

func TestMCP_UpdateEntry(t *testing.T) {
	fx := newFixture(t)
	tags, err := fx.store.ListTags(t.Context())
	if err != nil || len(tags) < 2 {
		t.Fatalf("ListTags: %v (%d)", err, len(tags))
	}
	tagA, tagB := tags[0].ID, tags[1].ID
	created, err := fx.store.CreateEntry(t.Context(), "orig", "meaning", "Original Person", nil)
	if err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	if err := fx.store.SetEntryTags(t.Context(), created.ID, []int64{tagA}); err != nil {
		t.Fatalf("SetEntryTags: %v", err)
	}

	// Partial update changes only supplied fields and preserves tags when tag_ids omitted.
	out, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "word": "updated"})
	if isErr {
		t.Fatalf("update_entry error: %s", text)
	}
	entry := out["entry"].(map[string]any)
	if entry["word"] != "updated" || entry["meaning"] != "meaning" || entry["person"] != "Original Person" {
		t.Fatalf("partial update = %+v", entry)
	}
	if got := len(mapSlice(t, out["tags"])); got != 1 {
		t.Errorf("tags preserved when omitted: got %d, want 1", got)
	}
	if audits := auditActions(t, fx.store, "entry.update"); len(audits) == 0 || !strings.Contains(audits[0].Detail, "word") {
		t.Errorf("missing entry.update audit: %+v", audits)
	}

	// tag_ids replaces the complete tag set; empty clears.
	out, isErr, text = callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "tag_ids": []int64{tagB}})
	if isErr {
		t.Fatalf("update tags error: %s", text)
	}
	tagList := mapSlice(t, out["tags"])
	if len(tagList) != 1 || int64(num(tagList[0]["id"])) != tagB {
		t.Errorf("tag replacement = %+v, want only %d", tagList, tagB)
	}
	out, isErr, text = callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "tag_ids": []int64{}})
	if isErr {
		t.Fatalf("clear tags error: %s", text)
	}
	if got := len(mapSlice(t, out["tags"])); got != 0 {
		t.Errorf("clear tags: got %d, want 0", got)
	}
	if audits := auditActions(t, fx.store, "entry.tags"); len(audits) < 3 || audits[0].Detail != "tags=" {
		t.Errorf("entry.tags audit = %+v", audits)
	}

	// Date update preserves time-of-day and date.
	out, isErr, text = callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "created_at": "2020-02-03"})
	if isErr {
		t.Fatalf("update date error: %s", text)
	}
	if got := out["entry"].(map[string]any)["created_at"].(string); !strings.HasPrefix(got, "2020-02-03T") {
		t.Errorf("created_at = %q, want 2020-02-03 prefix", got)
	}

	// Photo add then remove.
	photoB64 := base64.StdEncoding.EncodeToString(makePNG(t))
	out, isErr, text = callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "photo_base64": photoB64})
	if isErr {
		t.Fatalf("update photo error: %s", text)
	}
	if out["entry"].(map[string]any)["photo_url"] == nil {
		t.Errorf("photo_url missing after photo update: %+v", out["entry"])
	}
	out, isErr, text = callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "remove_photo": true})
	if isErr {
		t.Fatalf("remove photo error: %s", text)
	}
	if _, ok := out["entry"].(map[string]any)["photo_url"]; ok {
		t.Errorf("photo_url still present after removal: %+v", out["entry"])
	}
	if _, err := fx.store.GetEntryPhoto(t.Context(), created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("photo still stored after removal: %v", err)
	}
	// Conflict between photo and remove.
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "photo_base64": photoB64, "remove_photo": true}); !isErr || !strings.Contains(text, "choose either") {
		t.Errorf("photo+remove conflict: isErr=%v text=%q", isErr, text)
	}
	// Validation and not-found errors.
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID}); !isErr || !strings.Contains(text, "no fields") {
		t.Errorf("no fields: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "created_at": "03-02-2020"}); !isErr || !strings.Contains(text, "YYYY-MM-DD") {
		t.Errorf("bad date: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "word": "  ", "meaning": ""}); !isErr || !strings.Contains(text, "word is required") {
		t.Errorf("empty fields: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "word": "zzqwerty", "meaning": "zz correction"}); !isErr || !strings.Contains(strings.ToLower(text), "already exists") {
		t.Errorf("duplicate update: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": 999999, "word": "x"}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("missing entry update: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "tag_ids": []int64{-1}}); !isErr || !strings.Contains(text, "positive") {
		t.Errorf("bad tag id update: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "word": "x", "extra": 1}); !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("strict update args: isErr=%v text=%q", isErr, text)
	}

	// A trashed entry is not updatable through MCP.
	if _, err := fx.store.SoftDeleteEntries(t.Context(), []int64{created.ID}); err != nil {
		t.Fatalf("SoftDeleteEntries: %v", err)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_entry", map[string]any{"id": created.ID, "word": "nope"}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("update trashed: isErr=%v text=%q", isErr, text)
	}
}

func TestMCP_DeleteAndRestoreEntries(t *testing.T) {
	fx := newFixture(t)
	out, _, _ := callTool(t, fx.mux, "list_entries", map[string]any{"limit": 10})
	entries := mapSlice(t, out["entries"])
	if len(entries) < 2 {
		t.Fatalf("expected entries, got %d", len(entries))
	}
	id1, id2 := int64(num(entries[0]["id"])), int64(num(entries[1]["id"]))

	// Delete two entries.
	out, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": []int64{id1, id2}})
	if isErr {
		t.Fatalf("delete_entries error: %s", text)
	}
	if num(out["count"]) != 2 || len(mapSlice(t, out["deleted"])) != 2 {
		t.Fatalf("delete result = %+v, want 2 deleted", out)
	}
	// Deleted entries are no longer live.
	for _, id := range []int64{id1, id2} {
		if _, _, text := callTool(t, fx.mux, "get_entry", map[string]any{"id": id}); !strings.Contains(text, "not found") {
			t.Errorf("deleted entry %d still readable", id)
		}
	}
	// Deleting again changes nothing.
	out, isErr, text = callTool(t, fx.mux, "delete_entries", map[string]any{"ids": []int64{id1}})
	if isErr {
		t.Fatalf("delete again error: %s", text)
	}
	if num(out["count"]) != 0 {
		t.Errorf("second delete count = %v, want 0", out["count"])
	}
	// Audit exists.
	if audits := auditActions(t, fx.store, "entry.delete"); len(audits) < 2 {
		t.Errorf("entry.delete audits = %+v", audits)
	}

	// Restore one.
	out, isErr, text = callTool(t, fx.mux, "restore_entries", map[string]any{"ids": []int64{id1}})
	if isErr {
		t.Fatalf("restore_entries error: %s", text)
	}
	if num(out["count"]) != 1 || len(mapSlice(t, out["restored"])) != 1 {
		t.Fatalf("restore result = %+v, want 1 restored", out)
	}
	if _, isErr, text := callTool(t, fx.mux, "get_entry", map[string]any{"id": id1}); isErr {
		t.Errorf("restored entry not readable: %s", text)
	}
	// Restoring a live entry is a no-op.
	out, isErr, text = callTool(t, fx.mux, "restore_entries", map[string]any{"ids": []int64{id1}})
	if isErr {
		t.Fatalf("restore live error: %s", text)
	}
	if num(out["count"]) != 0 {
		t.Errorf("restore live count = %v, want 0", out["count"])
	}
	if audits := auditActions(t, fx.store, "entry.restore"); len(audits) < 2 {
		t.Errorf("entry.restore audits = %+v", audits)
	}

	// Bounds: 0 and 101 ids rejected; non-positive ids rejected; empty rejected.
	if _, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": []int64{}}); !isErr || !strings.Contains(text, "between 1 and 100") {
		t.Errorf("empty ids: isErr=%v text=%q", isErr, text)
	}
	tooMany := make([]int64, 101)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	if _, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": tooMany}); !isErr || !strings.Contains(text, "between 1 and 100") {
		t.Errorf("101 ids: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "restore_entries", map[string]any{"ids": tooMany}); !isErr || !strings.Contains(text, "between 1 and 100") {
		t.Errorf("restore 101 ids: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": []int64{0}}); !isErr || !strings.Contains(text, "positive") {
		t.Errorf("zero id: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "restore_entries", map[string]any{"ids": []int64{-5}}); !isErr || !strings.Contains(text, "positive") {
		t.Errorf("negative id: isErr=%v text=%q", isErr, text)
	}
	// Exactly 100 ids accepted by validation (ids that don't exist just change 0).
	exact := make([]int64, 100)
	for i := range exact {
		exact[i] = int64(100000 + i)
	}
	if out, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": exact}); isErr || num(out["count"]) != 0 {
		t.Errorf("100 ids should validate: isErr=%v text=%q out=%+v", isErr, text, out)
	}
	// Strict args.
	if _, isErr, text := callTool(t, fx.mux, "delete_entries", map[string]any{"ids": []int64{id1}, "force": true}); !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("strict delete args: isErr=%v text=%q", isErr, text)
	}
}

func TestMCP_Tags(t *testing.T) {
	fx := newFixture(t)
	out, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "Spoonerism", "color": "#AABBCC"})
	if isErr {
		t.Fatalf("create_tag error: %s", text)
	}
	tag := out["tag"].(map[string]any)
	tagID := int64(num(tag["id"]))
	if tag["name"] != "Spoonerism" || tag["slug"] != "spoonerism" || tag["color"] != "#aabbcc" {
		t.Fatalf("created tag = %+v", tag)
	}
	if audits := auditActions(t, fx.store, "tag.create"); len(audits) == 0 || audits[0].Detail != "name=Spoonerism" {
		t.Errorf("tag.create audits = %+v", audits)
	}
	// Duplicate name, case-insensitive.
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "spoonerism", "color": "#aabbcc"}); !isErr || !strings.Contains(strings.ToLower(text), "already exists") {
		t.Errorf("duplicate tag: isErr=%v text=%q", isErr, text)
	}
	// Validation.
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "", "color": "#aabbcc"}); !isErr || !strings.Contains(text, "name is required") {
		t.Errorf("empty tag name: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "!!!", "color": "#aabbcc"}); !isErr || !strings.Contains(text, "letter or digit") {
		t.Errorf("slugless tag: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "ok", "color": "red"}); !isErr || !strings.Contains(text, "hex") {
		t.Errorf("bad color: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": strings.Repeat("x", store.MaxTagNameLen+1), "color": "#aabbcc"}); !isErr || !strings.Contains(text, "at most") {
		t.Errorf("long tag name: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "create_tag", map[string]any{"name": "ok", "color": "#aabbcc", "slug": "custom"}); !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("strict create_tag args: isErr=%v text=%q", isErr, text)
	}

	// Update only name preserves color and leaves slug unchanged.
	out, isErr, text = callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID, "name": "Malapropism"})
	if isErr {
		t.Fatalf("update_tag name error: %s", text)
	}
	tag = out["tag"].(map[string]any)
	if tag["name"] != "Malapropism" || tag["color"] != "#aabbcc" || tag["slug"] != "spoonerism" {
		t.Errorf("name-only update = %+v", tag)
	}
	if audits := auditActions(t, fx.store, "tag.rename"); len(audits) == 0 || !strings.Contains(audits[0].Detail, "old=Spoonerism new=Malapropism") {
		t.Errorf("tag.rename audits = %+v", audits)
	}
	// Update only color preserves name.
	out, isErr, text = callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID, "color": "#123456"})
	if isErr {
		t.Fatalf("update_tag color error: %s", text)
	}
	tag = out["tag"].(map[string]any)
	if tag["name"] != "Malapropism" || tag["color"] != "#123456" || tag["slug"] != "spoonerism" {
		t.Errorf("color-only update = %+v", tag)
	}
	if audits := auditActions(t, fx.store, "tag.color"); len(audits) == 0 || !strings.Contains(audits[0].Detail, "old=#aabbcc new=#123456") {
		t.Errorf("tag.color audits = %+v", audits)
	}
	// Validation and errors.
	if _, isErr, text := callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID}); !isErr || !strings.Contains(text, "no fields") {
		t.Errorf("update_tag no fields: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID, "color": "nope"}); !isErr || !strings.Contains(text, "hex") {
		t.Errorf("update_tag bad color: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID, "name": "typo"}); !isErr || !strings.Contains(strings.ToLower(text), "already exists") {
		t.Errorf("update_tag duplicate name: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_tag", map[string]any{"id": 999999, "name": "x"}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("update_tag not found: isErr=%v text=%q", isErr, text)
	}
	if _, isErr, text := callTool(t, fx.mux, "update_tag", map[string]any{"id": tagID, "name": "x", "slug": "y"}); !isErr || !strings.Contains(text, "unknown field") {
		t.Errorf("strict update_tag args: isErr=%v text=%q", isErr, text)
	}
}

func TestMCP_AuditAuthFailureAndActorFields(t *testing.T) {
	fx := newFixture(t)

	// Rejected bearer attempt records an anonymous failure without the token.
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer wrong-secret-token")
	req.Header.Set("User-Agent", "MCPAudit/1.0")
	rec := httptest.NewRecorder()
	fx.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer = %d, want 401", rec.Code)
	}
	fails := auditActions(t, fx.store, "mcp.auth.failure")
	if len(fails) != 1 {
		t.Fatalf("mcp.auth.failure rows = %d, want 1", len(fails))
	}
	fail := fails[0]
	if fail.ActorType != "anonymous" || fail.AuthMethod != "bearer" ||
		fail.Outcome != "failure" || fail.EntityType != "mcp" ||
		fail.IP == "" || fail.UserAgent != "MCPAudit/1.0" {
		t.Fatalf("mcp auth failure audit = %+v", fail)
	}
	if strings.Contains(fail.Detail, "wrong-secret-token") || strings.Contains(fail.Summary, "wrong-secret-token") {
		t.Fatalf("mcp auth failure audit leaked token: %+v", fail)
	}

	// Successful write records api_token/bearer actor fields.
	if _, isErr, text := callTool(t, fx.mux, "create_entry", map[string]any{
		"word": "auditmcp", "meaning": "audit mcp",
	}); isErr {
		t.Fatalf("create_entry error: %s", text)
	}
	rows := auditActions(t, fx.store, "entry.create")
	if len(rows) == 0 {
		t.Fatal("entry.create audit row was not recorded")
	}
	row := rows[len(rows)-1]
	if row.ActorName != "mcp" || row.ActorType != "api_token" ||
		row.ActorRole != "editor" || row.AuthMethod != "bearer" ||
		row.EntityType != "entry" || row.EntityID == "" || row.Outcome != "success" {
		t.Fatalf("mcp entry.create audit = %+v", row)
	}
}
