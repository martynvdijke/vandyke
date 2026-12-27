package admin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/store"
)

// maxAuditUserAgent bounds the stored User-Agent header.
const maxAuditUserAgent = 256

// auditPageData backs the read-only audit viewer.
type auditPageData struct {
	Admin   store.Admin
	Umami   config.Umami
	CSRF    string
	Entries []store.AuditEntry
	Total   int
	Page    int
	Pages   int
	PerPage int

	FilterAction     string
	FilterActor      string
	FilterEntityType string
	FilterEntityID   string
	FilterIP         string
	FilterOutcome    string
	FilterFrom       string
	FilterTo         string
}

func truncateAuditUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if len(ua) > maxAuditUserAgent {
		return ua[:maxAuditUserAgent]
	}
	return ua
}

// deriveAuditEntity maps an action/subject pair onto the structured entity
// columns for callers that use the concise auditAs helper.
func deriveAuditEntity(action, subject string) (string, string) {
	prefix, _, _ := strings.Cut(action, ".")
	switch prefix {
	case "entry", "tag", "admin", "session", "webhook", "settings", "export", "import", "search", "mcp":
		entityType := prefix
		if prefix == "settings" || prefix == "search" || prefix == "mcp" {
			return entityType, ""
		}
		if prefix == "export" || prefix == "import" {
			return entityType, ""
		}
		if subject == "" || subject == entityType {
			return entityType, ""
		}
		return entityType, subject
	case "account":
		return "admin", subject
	case "login", "logout":
		return "session", ""
	default:
		return prefix, ""
	}
}

// writeAudit fills the request-derived defaults and appends one audit row,
// logging but never surfacing a failure so the audited action still commits.
func (a *Admin) writeAudit(r *http.Request, rec store.AuditRecord) {
	if rec.IP == "" {
		rec.IP = clientIP(r, a.cfg.TrustProxy)
	}
	if rec.UserAgent == "" {
		rec.UserAgent = truncateAuditUserAgent(r.UserAgent())
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if rec.Outcome == "" {
		rec.Outcome = "success"
	}
	if rec.EntityType == "" && rec.Subject != "" {
		rec.EntityType, rec.EntityID = deriveAuditEntity(rec.Action, rec.Subject)
	}
	if rec.Summary == "" {
		rec.Summary = rec.Detail
	}
	if err := a.store.RecordAudit(r.Context(), rec); err != nil {
		a.logger.Error("record audit", "action", rec.Action, "error", err)
	}
}

// auditAs records an action for the authenticated admin in the request.
func (a *Admin) auditAs(r *http.Request, action, subject, detail string) {
	a.auditAsOutcome(r, "success", action, subject, detail)
}

// auditAsOutcome records an action for the authenticated admin with an explicit
// outcome (success, failure or denied).
func (a *Admin) auditAsOutcome(r *http.Request, outcome, action, subject, detail string) {
	state := stateFrom(r)
	id := state.Admin.ID
	authMethod := "session"
	if state.Admin.IsOIDC() {
		authMethod = "oidc"
	}
	entityType, entityID := deriveAuditEntity(action, subject)
	a.writeAudit(r, store.AuditRecord{
		ActorID:    &id,
		ActorName:  adminActorName(state.Admin),
		ActorType:  "admin",
		ActorRole:  state.Admin.Role,
		AuthMethod: authMethod,
		Action:     action,
		Subject:    subject,
		Detail:     detail,
		EntityType: entityType,
		EntityID:   entityID,
		Outcome:    outcome,
	})
}

// adminActorName snapshots a human-identifiable name for the audit row.
func adminActorName(admin store.Admin) string {
	switch {
	case admin.Username != "":
		return admin.Username
	case admin.DisplayName != "":
		return admin.DisplayName
	default:
		return admin.Email
	}
}

func auditFilterFromRequest(r *http.Request) store.AuditFilter {
	q := r.URL.Query()
	page := 1
	if n, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && n > 0 {
		page = n
	}
	perPage := 50
	if n, err := strconv.Atoi(strings.TrimSpace(q.Get("per_page"))); err == nil && n > 0 {
		perPage = n
	}
	return store.AuditFilter{
		Action:     strings.TrimSpace(q.Get("action")),
		Actor:      strings.TrimSpace(q.Get("actor")),
		EntityType: strings.TrimSpace(q.Get("entity_type")),
		EntityID:   strings.TrimSpace(q.Get("entity_id")),
		IP:         strings.TrimSpace(q.Get("ip")),
		Outcome:    strings.TrimSpace(q.Get("outcome")),
		From:       strings.TrimSpace(q.Get("from")),
		To:         strings.TrimSpace(q.Get("to")),
		Page:       page,
		PerPage:    perPage,
	}
}

// handleAudit renders the paginated, filterable audit trail. There is no route
// that edits or deletes a row.
func (a *Admin) handleAudit(rw http.ResponseWriter, r *http.Request) {
	filter := auditFilterFromRequest(r)
	filter.PerPage = 50
	pageData, err := a.store.ListAudit(r.Context(), filter)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	state := stateFrom(r)
	a.render(rw, http.StatusOK, "admin-audit", auditPageData{
		Admin:            state.Admin,
		Umami:            a.settings.Current(),
		CSRF:             state.Session.CSRFToken,
		Entries:          pageData.Entries,
		Total:            pageData.Total,
		Page:             pageData.Page,
		Pages:            pageData.Pages,
		PerPage:          pageData.PerPage,
		FilterAction:     filter.Action,
		FilterActor:      filter.Actor,
		FilterEntityType: filter.EntityType,
		FilterEntityID:   filter.EntityID,
		FilterIP:         filter.IP,
		FilterOutcome:    filter.Outcome,
		FilterFrom:       filter.From,
		FilterTo:         filter.To,
	})
}

type auditJSONEntry struct {
	ID         int64  `json:"id"`
	CreatedAt  string `json:"created_at"`
	ActorID    *int64 `json:"actor_id"`
	ActorName  string `json:"actor_name"`
	ActorType  string `json:"actor_type"`
	ActorRole  string `json:"actor_role"`
	AuthMethod string `json:"auth_method"`
	Action     string `json:"action"`
	Subject    string `json:"subject"`
	Detail     string `json:"detail"`
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Summary    string `json:"summary"`
	Outcome    string `json:"outcome"`
	Metadata   string `json:"metadata"`
	UserAgent  string `json:"user_agent"`
	IP         string `json:"ip"`
}

type auditJSONResponse struct {
	Entries []auditJSONEntry `json:"entries"`
	Total   int              `json:"total"`
	Page    int              `json:"page"`
	Pages   int              `json:"pages"`
	PerPage int              `json:"per_page"`
}

// handleAuditJSON serves the same owner-only audit trail as paginated JSON
// with the documented actor/action/entity/ip/outcome/date filters.
func (a *Admin) handleAuditJSON(rw http.ResponseWriter, r *http.Request) {
	filter := auditFilterFromRequest(r)
	pageData, err := a.store.ListAudit(r.Context(), filter)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	rows := make([]auditJSONEntry, 0, len(pageData.Entries))
	for _, e := range pageData.Entries {
		rows = append(rows, auditJSONEntry{
			ID: e.ID, CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339),
			ActorID: e.ActorID, ActorName: e.ActorName, ActorType: e.ActorType,
			ActorRole: e.ActorRole, AuthMethod: e.AuthMethod, Action: e.Action,
			Subject: e.Subject, Detail: e.Detail, EntityType: e.EntityType,
			EntityID: e.EntityID, Summary: e.Summary, Outcome: e.Outcome,
			Metadata: e.Metadata, UserAgent: e.UserAgent, IP: e.IP,
		})
	}
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(rw).Encode(auditJSONResponse{
		Entries: rows, Total: pageData.Total, Page: pageData.Page,
		Pages: pageData.Pages, PerPage: pageData.PerPage,
	})
}
