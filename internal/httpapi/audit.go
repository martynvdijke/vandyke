package httpapi

import (
	"net/http"
	"strings"
	"time"

	"vandyke.thor.edu/vandyke/internal/httpx"
	"vandyke.thor.edu/vandyke/internal/store"
)

const maxAuditUserAgent = 256

func truncateAuditUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if len(ua) > maxAuditUserAgent {
		return ua[:maxAuditUserAgent]
	}
	return ua
}

// recordAudit appends one API audit row, deriving IP and User-Agent from the
// request and logging failures without affecting the response.
func (a *API) recordAudit(r *http.Request, rec store.AuditRecord) {
	if rec.IP == "" {
		rec.IP = httpx.ClientIP(r, a.trustProxy)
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
	if err := a.store.RecordAudit(r.Context(), rec); err != nil {
		a.logger.Error("record api audit", "action", rec.Action, "error", err)
	}
}
