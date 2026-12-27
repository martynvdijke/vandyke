package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/store"
)

func allAuditRows(t *testing.T, st *store.Store) []store.AuditEntry {
	t.Helper()
	page, err := st.ListAudit(t.Context(), store.AuditFilter{PerPage: 200})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	return page.Entries
}

func findAudit(rows []store.AuditEntry, action, outcome string) (store.AuditEntry, bool) {
	for _, row := range rows {
		if row.Action == action && (outcome == "" || row.Outcome == outcome) {
			return row, true
		}
	}
	return store.AuditEntry{}, false
}

func TestAuditAccountPrefsImportAndExports(t *testing.T) {
	srv, client, st := newAdminTestServer(t, testConfig())
	csrf := setupAdmin(t, srv, client)
	owner, err := st.GetAdminByUsername(t.Context(), "owner")
	if err != nil {
		t.Fatalf("GetAdminByUsername: %v", err)
	}

	post := func(path string, form url.Values) *http.Response {
		form.Set("csrf", csrf)
		return postForm(t, client, srv.URL+path, form)
	}
	// Wrong current password is a recorded failure; the secrets never appear.
	if resp := post("/admin/account/password", url.Values{
		"current_password": {"wrong-secret-xyz"},
		"new_password":     {"brand new password 1"},
		"confirm_password": {"brand new password 1"},
	}); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("wrong current password = %d, want 422", resp.StatusCode)
	}
	if resp := post("/admin/account/password", url.Values{
		"current_password": {"correct horse battery"},
		"new_password":     {"brand new password 1"},
		"confirm_password": {"brand new password 1"},
	}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("password change = %d, want 303", resp.StatusCode)
	}
	if resp := post("/admin/account/notifications", url.Values{
		"realtime_enabled": {"1"}, "entry_created": {"1"},
	}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("notifications = %d, want 303", resp.StatusCode)
	}

	rows := importEnvelopeJSON(t, []store.ExportRow{{
		ID: 501, Word: "importedword", Meaning: "from file", Person: "Importer",
	}})
	if resp, body := uploadImport(t, client, srv.URL+"/admin/import", csrf, "import.json",
		rows, "apply", "skip", true); resp.StatusCode != http.StatusOK {
		t.Fatalf("import apply = %d: %s", resp.StatusCode, body)
	}

	for _, path := range []string{"/admin/export.json", "/admin/export.csv", "/admin/export.zip"} {
		resp, _ := get(t, client, srv.URL+path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
	}

	all := allAuditRows(t, st)
	failure, ok := findAudit(all, "admin.password_change", "failure")
	if !ok {
		t.Fatal("password change failure was not audited")
	}
	if failure.ActorType != "admin" || failure.ActorRole != store.RoleOwner || failure.AuthMethod != "session" {
		t.Fatalf("password failure actor fields = %+v", failure)
	}
	if failure.EntityType != "admin" || failure.EntityID == "" || failure.IP == "" || failure.UserAgent == "" {
		t.Fatalf("password failure missing request/entity fields: %+v", failure)
	}
	success, ok := findAudit(all, "admin.password_change", "success")
	if !ok || success.ActorID == nil || *success.ActorID != owner.ID {
		t.Fatalf("password change success = %+v (%v)", success, ok)
	}
	prefs, ok := findAudit(all, "account.notifications_update", "success")
	if !ok || !strings.Contains(prefs.Detail, "realtime=true") || !strings.Contains(prefs.Detail, "web_push=false") {
		t.Fatalf("notifications audit = %+v (%v)", prefs, ok)
	}
	imported, ok := findAudit(all, "import.apply", "success")
	if !ok || !strings.Contains(imported.Detail, "created=1") {
		t.Fatalf("import audit = %+v (%v)", imported, ok)
	}
	for _, action := range []string{"export.json", "export.csv", "export.zip"} {
		if _, ok := findAudit(all, action, "success"); !ok {
			t.Errorf("export action %q was not audited", action)
		}
	}

	secrets := []string{"wrong-secret-xyz", "brand new password 1", "correct horse battery",
		"$2a$", "$2b$", "vandyke_admin"}
	for _, row := range all {
		joined := strings.Join([]string{row.Detail, row.Summary, row.Metadata, row.Subject, row.UserAgent}, " ")
		for _, secret := range secrets {
			if strings.Contains(joined, secret) {
				t.Fatalf("audit row %s leaked secret %q: %+v", row.Action, secret, row)
			}
		}
	}
}

func TestAuditFailedOIDCAndLoginLimiter(t *testing.T) {
	provider := newFakeOIDC(t)
	srv, client, st := newAdminTestServer(t, config.Config{
		AdminLoginRatePerMinute: 1, AdminLoginRateBurst: 1, TrustProxy: true,
		OIDC: config.OIDC{
			Issuer: provider.server.URL, ClientID: "client", ClientSecret: "secret",
		},
	})

	// OIDC provider error: no session cookies needed.
	req, err := http.NewRequest(http.MethodGet,
		srv.URL+"/admin/oidc/callback?error=access_denied&state=leakstate123", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("User-Agent", "AuditTest/1.0")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("oidc callback: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oidc callback status = %d, want 400", resp.StatusCode)
	}

	// First bad-password attempt consumes the 1-per-minute limiter, second is
	// rejected as denied.
	attempt := func() int {
		body := url.Values{"username": {"owner"}, "password": {"bad password value"}}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/admin/login", strings.NewReader(body.Encode()))
		if err != nil {
			t.Fatalf("new login request: %v", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", "198.51.100.23")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// The server has no admin yet, so login redirects to setup; create one
	// first through the store.
	if _, err := st.CreateFirstAdmin(t.Context(), "owner", "hash"); err != nil {
		t.Fatalf("CreateFirstAdmin: %v", err)
	}
	if code := attempt(); code != http.StatusUnauthorized {
		t.Fatalf("first login attempt = %d, want 401", code)
	}
	if code := attempt(); code != http.StatusTooManyRequests {
		t.Fatalf("second login attempt = %d, want 429", code)
	}

	all := allAuditRows(t, st)
	oidcFail, ok := findAudit(all, "login.failure", "failure")
	if !ok {
		t.Fatal("OIDC failure was not audited")
	}
	var oidcRow store.AuditEntry
	for _, row := range all {
		if row.AuthMethod == "oidc" && row.Action == "login.failure" {
			oidcRow = row
			break
		}
	}
	if oidcRow.ID == 0 || oidcRow.Outcome != "failure" || oidcRow.IP != "203.0.113.7" ||
		oidcRow.UserAgent != "AuditTest/1.0" || oidcRow.ActorType != "anonymous" {
		t.Fatalf("oidc failure audit = %+v (first failure %+v)", oidcRow, oidcFail)
	}
	if strings.Contains(oidcRow.Detail, "leakstate123") || strings.Contains(oidcRow.Detail, "access") == false {
		t.Fatalf("oidc failure detail = %q", oidcRow.Detail)
	}
	denied, ok := findAudit(all, "login.failure", "denied")
	if !ok || denied.IP != "198.51.100.23" || denied.ActorName != "owner" || denied.Detail != "rate limited" {
		t.Fatalf("login limiter audit = %+v (%v)", denied, ok)
	}
	if strings.Contains(denied.Detail, "bad password value") {
		t.Fatalf("login failure leaked password: %q", denied.Detail)
	}
}

func TestAuditViewerAndJSONFilters(t *testing.T) {
	srv, client, st := newAdminTestServer(t, testConfig())
	setupAdmin(t, srv, client)
	owner, err := st.GetAdminByUsername(t.Context(), "owner")
	if err != nil {
		t.Fatalf("GetAdminByUsername: %v", err)
	}
	entry, err := st.CreateEntry(t.Context(), "filterword", "filter", "", nil)
	if err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	form := url.Values{
		"csrf": {csrfFrom(t, mustGet(t, client, srv.URL+"/admin"))},
		"word": {"filterword2"}, "meaning": {"filter"},
	}
	if resp := postForm(t, client, srv.URL+"/admin/entries/"+fmt.Sprint(entry.ID), form); resp.StatusCode != http.StatusSeeOther {
		// update requires word/meaning only; the redirect marks success.
		t.Fatalf("entry update = %d", resp.StatusCode)
	}

	resp, body := get(t, client, srv.URL+"/admin/audit?action=entry.update&entity_type=entry&entity_id="+
		fmt.Sprint(entry.ID)+"&outcome=success&actor=owner&ip=127.0.0.1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("audit viewer = %d", resp.StatusCode)
	}
	for _, want := range []string{"entity_type", "Outcome", "User agent", "Metadata", "entry.update"} {
		if !strings.Contains(body, want) {
			t.Errorf("audit viewer missing %q", want)
		}
	}
	if !strings.Contains(body, "changed: word") {
		t.Error("audit viewer did not show the matched row detail")
	}

	resp, body = get(t, client, srv.URL+"/admin/audit.json?action=entry.update&entity_type=entry&entity_id="+
		fmt.Sprint(entry.ID)+"&outcome=success&actor=owner&ip=127.0.0.1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("audit json = %d", resp.StatusCode)
	}
	var payload struct {
		Entries []struct {
			Action     string `json:"action"`
			ActorName  string `json:"actor_name"`
			ActorType  string `json:"actor_type"`
			ActorRole  string `json:"actor_role"`
			AuthMethod string `json:"auth_method"`
			EntityType string `json:"entity_type"`
			EntityID   string `json:"entity_id"`
			Outcome    string `json:"outcome"`
			IP         string `json:"ip"`
			UserAgent  string `json:"user_agent"`
		} `json:"entries"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode audit json: %v (%s)", err, body)
	}
	if payload.Total != 1 || len(payload.Entries) != 1 {
		t.Fatalf("audit json total = %d entries = %d (%s)", payload.Total, len(payload.Entries), body)
	}
	got := payload.Entries[0]
	if got.Action != "entry.update" || got.ActorName != "owner" ||
		got.ActorType != "admin" || got.ActorRole != store.RoleOwner ||
		got.AuthMethod != "session" || got.EntityType != "entry" ||
		got.EntityID != fmt.Sprint(entry.ID) || got.Outcome != "success" ||
		got.IP == "" || got.UserAgent == "" {
		t.Fatalf("audit json row = %+v", got)
	}

	// The JSON endpoint is owner-only like the HTML viewer.
	createLocalAdmin(t, st, "editor2", "editor password 2", store.RoleEditor)
	editorClient := newAdminClient()
	loginAs(t, srv, editorClient, "editor2", "editor password 2")
	resp, _ = get(t, editorClient, srv.URL+"/admin/audit.json")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("editor audit json = %d, want 403", resp.StatusCode)
	}
	_ = owner
}

func TestSetupFailureAuditedWithoutToken(t *testing.T) {
	srv, client, st := newAdminTestServer(t, config.Config{
		AdminLoginRatePerMinute: 1000, AdminLoginRateBurst: 100,
		AdminSetupToken: "setup-secret-token",
	})
	resp := postForm(t, client, srv.URL+"/admin/setup", url.Values{
		"username": {"owner"}, "password": {"correct horse battery"},
		"confirm": {"correct horse battery"}, "token": {"wrong-secret-token"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad setup token = %d, want 403", resp.StatusCode)
	}
	rows := allAuditRows(t, st)
	fail, ok := findAudit(rows, "admin.create", "failure")
	if !ok {
		t.Fatal("setup failure was not audited")
	}
	if fail.ActorName != "owner" || fail.ActorType != "anonymous" ||
		fail.AuthMethod != "password" || fail.EntityType != "admin" || fail.IP == "" {
		t.Fatalf("setup failure audit = %+v", fail)
	}
	for _, secret := range []string{"wrong-secret-token", "setup-secret-token", "correct horse battery"} {
		if strings.Contains(fail.Detail+fail.Summary+fail.Metadata, secret) {
			t.Fatalf("setup failure audit leaked %q: %+v", secret, fail)
		}
	}

	resp = postForm(t, client, srv.URL+"/admin/setup", url.Values{
		"username": {"owner"}, "password": {"correct horse battery"},
		"confirm": {"correct horse battery"}, "token": {"setup-secret-token"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup success = %d, want 303", resp.StatusCode)
	}
	rows = allAuditRows(t, st)
	success, ok := findAudit(rows, "admin.create", "success")
	if !ok || success.ActorRole != "owner" || success.EntityType != "admin" ||
		success.EntityID == "" || success.AuthMethod != "password" {
		t.Fatalf("setup success audit = %+v (%v)", success, ok)
	}
}
