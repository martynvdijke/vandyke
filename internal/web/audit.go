package web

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

// recordAudit appends one audit row for a public web request. Failures are
// logged and never block the response.
func (w *Web) recordAudit(r *http.Request, rec store.AuditRecord) {
	if rec.IP == "" {
		rec.IP = httpx.ClientIP(r, w.trustProxy)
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
	if err := w.store.RecordAudit(r.Context(), rec); err != nil {
		w.logger.Error("record web audit", "action", rec.Action, "error", err)
	}
}
