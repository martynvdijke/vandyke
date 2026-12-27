package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"vandyke.thor.edu/vandyke/internal/auth"
	"vandyke.thor.edu/vandyke/internal/config"
	"vandyke.thor.edu/vandyke/internal/httpx"
	"vandyke.thor.edu/vandyke/internal/store"
)

// adminSessionCookie is the cookie the admin UI sets after a successful login.
// The API only reads it to associate a browser push subscription with the
// administrator who created it; it does not authenticate any API request.
const adminSessionCookie = "vandyke_admin"

const (
	maxPushDeviceBody       = 8 << 10
	maxPushSubscriptionBody = 16 << 10
)

type pushFirebaseConfig struct {
	APIKey            string `json:"api_key"`
	AppID             string `json:"app_id"`
	MessagingSenderID string `json:"messaging_sender_id"`
	ProjectID         string `json:"project_id"`
}

type pushConfigResponse struct {
	Enabled        bool               `json:"enabled"`
	Realtime       bool               `json:"realtime"`
	WebPush        bool               `json:"web_push"`
	Android        bool               `json:"android"`
	VAPIDPublicKey string             `json:"vapid_public_key"`
	Firebase       pushFirebaseConfig `json:"firebase"`
}

// handlePushConfig exposes the non-secret client capability configuration.
func (a *API) handlePushConfig(rw http.ResponseWriter, _ *http.Request) {
	cfg := a.notifications()
	rw.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(rw, http.StatusOK, pushConfigResponse{
		Enabled:        cfg.Enabled,
		Realtime:       cfg.Realtime,
		WebPush:        cfg.WebPush,
		Android:        cfg.Android,
		VAPIDPublicKey: cfg.VAPIDPublicKey,
		Firebase: pushFirebaseConfig{
			APIKey:            cfg.FirebaseAPIKey,
			AppID:             cfg.FirebaseAppID,
			MessagingSenderID: cfg.FirebaseSenderID,
			ProjectID:         cfg.FCMProjectID,
		},
	})
}

// handleEvents streams realtime events. ServeHTTP clears the server write
// deadline itself, so this endpoint can stay open past WriteTimeout.
func (a *API) handleEvents(rw http.ResponseWriter, r *http.Request) {
	if a.notify == nil || a.notify.Hub() == nil {
		httpx.WriteError(rw, http.StatusServiceUnavailable, "internal_error", "realtime updates are unavailable")
		return
	}
	a.notify.Hub().ServeHTTP(rw, r)
}

type pushDeviceRequest struct {
	Token      string `json:"token"`
	Platform   string `json:"platform"`
	DeviceName string `json:"device_name"`
	AppVersion string `json:"app_version"`
}

// handleUpsertPushDevice registers or refreshes an Android FCM token.
func (a *API) handleUpsertPushDevice(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxPushDeviceBody)
	var input pushDeviceRequest
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.register",
			EntityType: "push_device", Outcome: "failure", Detail: "invalid request body",
			Summary: "push device registration rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "request body must be JSON: {\"token\": \"...\", \"platform\": \"android\"}")
		return
	}

	token := strings.TrimSpace(input.Token)
	if token == "" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.register",
			EntityType: "push_device", Outcome: "failure", Detail: "missing token",
			Summary: "push device registration rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	platform := strings.TrimSpace(input.Platform)
	if platform == "" {
		platform = "android"
	}
	if platform != "android" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.register",
			EntityType: "push_device", Outcome: "failure", Detail: "unsupported platform",
			Summary: "push device registration rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "platform must be android")
		return
	}

	device, err := a.store.UpsertPushDevice(r.Context(), store.PushDevice{
		Token:      token,
		Platform:   platform,
		DeviceName: strings.TrimSpace(input.DeviceName),
		AppVersion: strings.TrimSpace(input.AppVersion),
	})
	if err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.register",
			EntityType: "push_device", Outcome: "failure", Detail: "store error",
			Summary: "push device registration failed",
		})
		a.logger.Error("upsert push device", "error", err)
		httpx.WriteError(rw, http.StatusInternalServerError, "internal_error", "could not register the device")
		return
	}
	meta, _ := json.Marshal(map[string]any{
		"platform": device.Platform, "device_name": device.DeviceName,
		"app_version": device.AppVersion,
	})
	a.recordAudit(r, store.AuditRecord{
		ActorType: "device", AuthMethod: "device", Action: "push.device.register",
		ActorName: device.DeviceName, EntityType: "push_device",
		EntityID: strconv.FormatInt(device.ID, 10), Subject: strconv.FormatInt(device.ID, 10),
		Detail: "platform=" + device.Platform, Metadata: string(meta),
		Summary: fmt.Sprintf("device #%d registered (%s)", device.ID, device.Platform),
	})
	httpx.WriteJSON(rw, http.StatusCreated, map[string]int64{"id": device.ID})
}

// handleDeletePushDevice removes an FCM token. It is idempotent.
func (a *API) handleDeletePushDevice(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxPushDeviceBody)
	var input struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.delete",
			EntityType: "push_device", Outcome: "failure", Detail: "invalid request body",
			Summary: "push device removal rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "request body must be JSON: {\"token\": \"...\"}")
		return
	}
	token := strings.TrimSpace(input.Token)
	if token == "" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.delete",
			EntityType: "push_device", Outcome: "failure", Detail: "missing token",
			Summary: "push device removal rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	if err := a.store.DeletePushDevice(r.Context(), token); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "device", AuthMethod: "device", Action: "push.device.delete",
			EntityType: "push_device", Outcome: "failure", Detail: "store error",
			Summary: "push device removal failed",
		})
		a.logger.Error("delete push device", "error", err)
		httpx.WriteError(rw, http.StatusInternalServerError, "internal_error", "could not remove the device")
		return
	}
	a.recordAudit(r, store.AuditRecord{
		ActorType: "device", AuthMethod: "device", Action: "push.device.delete",
		EntityType: "push_device", Detail: "device token removed",
		Summary: "push device removed",
	})
	rw.WriteHeader(http.StatusNoContent)
}

type webPushSubscriptionRequest struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// handleUpsertWebPushSubscription stores a browser subscription, associating it
// with the signed-in administrator when the admin cookie resolves.
func (a *API) handleUpsertWebPushSubscription(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxPushSubscriptionBody)
	var input webPushSubscriptionRequest
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.register",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "invalid request body",
			Summary: "web push subscription rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "request body must be JSON: {\"endpoint\": \"...\", \"keys\": {...}}")
		return
	}

	endpoint := strings.TrimSpace(input.Endpoint)
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.register",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "invalid endpoint",
			Summary: "web push subscription rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "endpoint must be an absolute https URL")
		return
	}
	p256dh := strings.TrimSpace(input.Keys.P256DH)
	authKey := strings.TrimSpace(input.Keys.Auth)
	if p256dh == "" || authKey == "" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.register",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "missing subscription keys",
			Summary: "web push subscription rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "keys.p256dh and keys.auth are required")
		return
	}

	var (
		adminID    *int64
		adminName  string
		adminRole  string
		adminType  = "anonymous"
		authMethod = "none"
	)
	if cookie, cookieErr := r.Cookie(adminSessionCookie); cookieErr == nil && cookie.Value != "" {
		if info, sessionErr := a.store.GetSession(r.Context(), auth.HashToken(cookie.Value)); sessionErr == nil {
			id := info.Admin.ID
			adminID = &id
			adminType = "admin"
			authMethod = "session"
			adminRole = info.Admin.Role
			switch {
			case info.Admin.Username != "":
				adminName = info.Admin.Username
			case info.Admin.DisplayName != "":
				adminName = info.Admin.DisplayName
			default:
				adminName = info.Admin.Email
			}
		}
	}

	sub, err := a.store.UpsertWebPushSubscription(r.Context(), store.WebPushSubscription{
		Endpoint:  endpoint,
		P256DH:    p256dh,
		Auth:      authKey,
		UserAgent: r.UserAgent(),
		AdminID:   adminID,
	})
	if err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: adminType, AuthMethod: authMethod, Action: "push.subscription.register",
			ActorID: adminID, ActorName: adminName, ActorRole: adminRole,
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "store error",
			Summary: "web push subscription registration failed",
		})
		a.logger.Error("upsert web push subscription", "error", err)
		httpx.WriteError(rw, http.StatusInternalServerError, "internal_error", "could not register the subscription")
		return
	}
	meta, _ := json.Marshal(map[string]any{"endpoint_host": parsed.Host})
	a.recordAudit(r, store.AuditRecord{
		ActorType: adminType, AuthMethod: authMethod, ActorID: adminID,
		ActorName: adminName, ActorRole: adminRole,
		Action: "push.subscription.register", EntityType: "web_push_subscription",
		EntityID: strconv.FormatInt(sub.ID, 10), Subject: strconv.FormatInt(sub.ID, 10),
		Detail: "host=" + parsed.Host, Metadata: string(meta),
		Summary: fmt.Sprintf("web push subscription #%d registered", sub.ID),
	})
	httpx.WriteJSON(rw, http.StatusCreated, map[string]int64{"id": sub.ID})
}

// handleDeleteWebPushSubscription removes a browser subscription. It is
// idempotent.
func (a *API) handleDeleteWebPushSubscription(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxPushSubscriptionBody)
	var input struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.delete",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "invalid request body",
			Summary: "web push subscription removal rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "request body must be JSON: {\"endpoint\": \"...\"}")
		return
	}
	endpoint := strings.TrimSpace(input.Endpoint)
	if endpoint == "" {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.delete",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "missing endpoint",
			Summary: "web push subscription removal rejected",
		})
		httpx.WriteError(rw, http.StatusBadRequest, "invalid_request", "endpoint is required")
		return
	}
	if err := a.store.DeleteWebPushSubscription(r.Context(), endpoint); err != nil {
		a.recordAudit(r, store.AuditRecord{
			ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.delete",
			EntityType: "web_push_subscription", Outcome: "failure", Detail: "store error",
			Summary: "web push subscription removal failed",
		})
		a.logger.Error("delete web push subscription", "error", err)
		httpx.WriteError(rw, http.StatusInternalServerError, "internal_error", "could not remove the subscription")
		return
	}
	detail := "subscription removed"
	if parsed, parseErr := url.Parse(endpoint); parseErr == nil && parsed.Host != "" {
		detail = "host=" + parsed.Host
	}
	a.recordAudit(r, store.AuditRecord{
		ActorType: "anonymous", AuthMethod: "none", Action: "push.subscription.delete",
		EntityType: "web_push_subscription", Detail: detail,
		Summary: "web push subscription removed",
	})
	rw.WriteHeader(http.StatusNoContent)
}

// notifications returns the effective configuration, or zero when no notifier
// is wired (as in most API unit tests).
func (a *API) notifications() config.Notifications {
	if a.notify == nil {
		return config.Notifications{}
	}
	return a.notify.Notifications()
}
