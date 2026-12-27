package admin

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"vandyke.thor.edu/vandyke/internal/auth"
	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/store"
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)

type loginPage struct {
	Umami    config.Umami
	Error    string
	Next     string
	Username string
	OIDC     bool
}

type setupPage struct {
	Umami         config.Umami
	Error         string
	TokenRequired bool
	Token         string
	Username      string
	OIDC          bool
}

func (a *Admin) handleLoginForm(rw http.ResponseWriter, r *http.Request) {
	count, err := a.store.AdminCount(r.Context())
	if err != nil {
		a.internalError(rw, err)
		return
	}
	if count == 0 {
		http.Redirect(rw, r, "/admin/setup", http.StatusSeeOther)
		return
	}
	if _, ok := a.session(r); ok {
		http.Redirect(rw, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	a.render(rw, http.StatusOK, "login", loginPage{
		Umami: a.settings.Current(),
		Next:  r.URL.Query().Get("next"),
		OIDC:  a.oidc != nil,
	})
}

func (a *Admin) handleLogin(rw http.ResponseWriter, r *http.Request) {
	if !a.parseBody(rw, r, maxAdminFormBytes) {
		return
	}
	count, err := a.store.AdminCount(r.Context())
	if err != nil {
		a.internalError(rw, err)
		return
	}
	if count == 0 {
		http.Redirect(rw, r, "/admin/setup", http.StatusSeeOther)
		return
	}
	next := safeNext(r.FormValue("next"))
	username := strings.TrimSpace(r.FormValue("username"))
	if !a.loginLimiter.Allow("login:" + clientIP(r, a.cfg.TrustProxy)) {
		a.writeAudit(r, store.AuditRecord{
			ActorName: username, ActorType: "anonymous", AuthMethod: "password",
			Action: "login.failure", EntityType: "admin",
			Outcome: "denied", Detail: "rate limited", Summary: "login attempt rate limited",
		})
		rw.Header().Set("Retry-After", "60")
		a.render(rw, http.StatusTooManyRequests, "login", loginPage{
			Umami: a.settings.Current(), Next: next, Username: username, OIDC: a.oidc != nil,
			Error: "Too many sign-in attempts. Try again in a minute.",
		})
		return
	}
	admin, err := a.store.GetAdminByUsername(r.Context(), username)
	if err != nil || !admin.HasPassword() || !auth.VerifyPassword(admin.PasswordHash, r.FormValue("password")) {
		// A disabled account looks like a bad credential to the caller; the
		// audit row still records the attempted username with no actor id.
		a.writeAudit(r, store.AuditRecord{
			ActorName: username, ActorType: "anonymous", AuthMethod: "password",
			Action: "login.failure", EntityType: "admin", Subject: username,
			Outcome: "failure", Detail: "invalid credentials",
			Summary: "login failed for " + username,
		})
		a.render(rw, http.StatusUnauthorized, "login", loginPage{
			Umami: a.settings.Current(), Next: next, Username: username, OIDC: a.oidc != nil,
			Error: "Invalid username or password.",
		})
		return
	}
	if err := a.startSession(rw, r, admin); err != nil {
		a.internalError(rw, err)
		return
	}
	a.writeAudit(r, store.AuditRecord{
		ActorID: &admin.ID, ActorName: adminActorName(admin), ActorType: "admin",
		ActorRole: admin.Role, AuthMethod: "password", Action: "login.success",
		EntityType: "admin", EntityID: strconv.FormatInt(admin.ID, 10),
		Subject: admin.Username, Detail: "password",
		Summary: adminActorName(admin) + " signed in with password",
	})
	http.Redirect(rw, r, next, http.StatusSeeOther)
}

func (a *Admin) handleLogout(rw http.ResponseWriter, r *http.Request) {
	a.auditAs(r, "logout", "", "")
	a.clearSession(rw, r)
	http.Redirect(rw, r, "/admin/login", http.StatusSeeOther)
}

func (a *Admin) handleSetupForm(rw http.ResponseWriter, r *http.Request) {
	count, err := a.store.AdminCount(r.Context())
	if err != nil {
		a.internalError(rw, err)
		return
	}
	if count > 0 {
		http.Redirect(rw, r, "/admin/login", http.StatusSeeOther)
		return
	}
	a.render(rw, http.StatusOK, "setup", setupPage{
		Umami:         a.settings.Current(),
		TokenRequired: a.cfg.AdminSetupToken != "",
		OIDC:          a.oidc != nil,
	})
}

func (a *Admin) handleSetup(rw http.ResponseWriter, r *http.Request) {
	if !a.parseBody(rw, r, maxAdminFormBytes) {
		return
	}
	count, err := a.store.AdminCount(r.Context())
	if err != nil {
		a.internalError(rw, err)
		return
	}
	if count > 0 {
		http.Redirect(rw, r, "/admin/login", http.StatusSeeOther)
		return
	}
	username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	token := r.FormValue("token")

	fail := func(status int, message string) {
		a.writeAudit(r, store.AuditRecord{
			ActorName: username, ActorType: "anonymous", AuthMethod: "password",
			Action: "admin.create", EntityType: "admin", EntityID: "",
			Outcome: "failure", Detail: message,
			Summary: "first-admin setup failed",
		})
		a.render(rw, status, "setup", setupPage{
			Umami:         a.settings.Current(),
			Error:         message,
			TokenRequired: a.cfg.AdminSetupToken != "",
			Token:         token,
			Username:      username,
			OIDC:          a.oidc != nil,
		})
	}

	if !a.loginLimiter.Allow("setup:" + clientIP(r, a.cfg.TrustProxy)) {
		fail(http.StatusTooManyRequests, "Too many attempts. Try again in a minute.")
		return
	}
	if a.cfg.AdminSetupToken != "" && !auth.TokensEqual(token, a.cfg.AdminSetupToken) {
		fail(http.StatusForbidden, "The setup token is incorrect.")
		return
	}
	if !usernamePattern.MatchString(username) {
		fail(http.StatusUnprocessableEntity, "Username must be 3–64 characters: letters, numbers, dots, dashes or underscores.")
		return
	}
	if len(password) < 10 || len(password) > 200 {
		fail(http.StatusUnprocessableEntity, "Password must be between 10 and 200 characters.")
		return
	}
	if password != confirm {
		fail(http.StatusUnprocessableEntity, "The passwords do not match.")
		return
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	admin, err := a.store.CreateFirstAdmin(r.Context(), username, hash)
	if errors.Is(err, store.ErrAdminExists) {
		http.Redirect(rw, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		a.internalError(rw, err)
		return
	}
	a.writeAudit(r, store.AuditRecord{
		ActorName: username, ActorType: "anonymous", ActorRole: "owner",
		AuthMethod: "password", Action: "admin.create",
		EntityType: "admin", EntityID: strconv.FormatInt(admin.ID, 10),
		Subject: strconv.FormatInt(admin.ID, 10), Detail: "first admin role=owner",
		Summary: username + " created first admin #" + strconv.FormatInt(admin.ID, 10),
	})
	if err := a.startSession(rw, r, admin); err != nil {
		a.internalError(rw, err)
		return
	}
	http.Redirect(rw, r, "/admin", http.StatusSeeOther)
}

func (a *Admin) handleOIDCStart(rw http.ResponseWriter, r *http.Request) {
	if a.oidc == nil {
		http.NotFound(rw, r)
		return
	}
	// No AdminCount gate here: when the instance is fresh, the first identity to
	// complete an OIDC login becomes the first admin. UpsertOIDCAdmin creates the
	// row, and /admin/setup stays available for the username/password route.
	state, err := auth.RandomToken(32)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	nonce, err := auth.RandomToken(32)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	verifier, _, err := auth.NewPKCE()
	if err != nil {
		a.internalError(rw, err)
		return
	}
	a.setOIDCCookie(rw, r, oidcStateCookie, state)
	a.setOIDCCookie(rw, r, oidcNonceCookie, nonce)
	a.setOIDCCookie(rw, r, oidcPKCECookie, verifier)
	http.Redirect(rw, r, a.oidc.AuthCodeURL(a.oidcRedirectURL(r), state, nonce, verifier), http.StatusSeeOther)
}

func (a *Admin) handleOIDCCallback(rw http.ResponseWriter, r *http.Request) {
	if a.oidc == nil {
		http.NotFound(rw, r)
		return
	}
	defer a.clearOIDCCookies(rw, r)
	fail := func(message string) {
		a.writeAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "oidc", Action: "login.failure",
			EntityType: "admin", Outcome: "failure", Detail: message,
			Summary: "OIDC sign-in failed: " + message,
		})
		a.render(rw, http.StatusBadRequest, "login", loginPage{
			Umami: a.settings.Current(), OIDC: true, Error: message,
		})
	}
	if providerErr := r.URL.Query().Get("error"); providerErr != "" {
		fail("The identity provider rejected the sign-in: " + providerErr)
		return
	}
	stateCookie, err := r.Cookie(oidcStateCookie)
	if err != nil || stateCookie.Value == "" || !auth.TokensEqual(stateCookie.Value, r.URL.Query().Get("state")) {
		fail("The sign-in session expired or was invalid. Please try again.")
		return
	}
	nonceCookie, err := r.Cookie(oidcNonceCookie)
	if err != nil || nonceCookie.Value == "" {
		fail("The sign-in session expired. Please try again.")
		return
	}
	pkceCookie, err := r.Cookie(oidcPKCECookie)
	if err != nil || pkceCookie.Value == "" {
		fail("The sign-in session expired. Please try again.")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		fail("The identity provider did not return an authorization code.")
		return
	}
	identity, err := a.oidc.Exchange(r.Context(), code, a.oidcRedirectURL(r), pkceCookie.Value, nonceCookie.Value)
	if err != nil {
		a.logger.Warn("oidc exchange failed", "error", err)
		fail("Could not verify the identity provider response. Please try again.")
		return
	}
	displayName := identity.Name
	if displayName == "" {
		displayName = identity.Username
	}
	admin, err := a.store.UpsertOIDCAdmin(r.Context(), identity.Issuer, identity.Subject, identity.Email, displayName)
	if err != nil {
		a.internalError(rw, err)
		return
	}
	if err := a.startSession(rw, r, admin); err != nil {
		a.internalError(rw, err)
		return
	}
	a.writeAudit(r, store.AuditRecord{
		ActorID: &admin.ID, ActorName: adminActorName(admin), ActorType: "admin",
		ActorRole: admin.Role, AuthMethod: "oidc", Action: "login.success",
		EntityType: "admin", EntityID: strconv.FormatInt(admin.ID, 10),
		Subject: adminActorName(admin), Detail: "oidc",
		Summary: adminActorName(admin) + " signed in with OIDC",
	})
	http.Redirect(rw, r, "/admin", http.StatusSeeOther)
}

func (a *Admin) setOIDCCookie(rw http.ResponseWriter, r *http.Request, name, value string) {
	http.SetCookie(rw, &http.Cookie{
		Name: name, Value: value, Path: "/admin", HttpOnly: true,
		Secure: a.secureCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: oidcCookieMaxAge,
	})
}

func (a *Admin) clearOIDCCookies(rw http.ResponseWriter, r *http.Request) {
	for _, name := range []string{oidcStateCookie, oidcNonceCookie, oidcPKCECookie} {
		http.SetCookie(rw, &http.Cookie{
			Name: name, Value: "", Path: "/admin", HttpOnly: true,
			Secure: a.secureCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: -1,
		})
	}
}

func safeNext(raw string) string {
	if raw == "" {
		return "/admin"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.IsAbs() || parsed.Host != "" {
		return "/admin"
	}
	if !strings.HasPrefix(parsed.Path, "/admin") || strings.HasPrefix(parsed.Path, "//") {
		return "/admin"
	}
	return parsed.RequestURI()
}
