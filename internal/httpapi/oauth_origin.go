package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
)

type oauthActivation struct {
	observer *service.OAuth
	once     sync.Once
	active   atomic.Pointer[Handler]
}

func (h *Handler) activateOAuth(ctx context.Context, log *slog.Logger, source string) (*Handler, error) {
	a := h.activation
	origin, issuer, err := a.observer.ConfiguredIssuer(ctx, log)
	if err != nil {
		log.Error("portal.oauth_origin_failed", "stage", "activation", "source", source, "cause", "key_reconciliation_failed",
			"visible", h.ClientKeys != nil && h.ClientKeys.Current().MCPOAuth.Origin != "", "outcome", "unavailable")
		return h, err
	}
	if issuer == nil {
		return h, nil
	}
	a.once.Do(func() {
		// The SDK binds tool metadata and callbacks at construction. Publish both
		// together so that in-flight calls keep their original catalog and issuer.
		active := *h
		active.activation = nil
		active.EnableOAuth(origin, issuer)
		active.InitMCP()
		a.active.Store(&active)
		log.Info("oauth.configured", "source", source, "issuer", origin, "audience", origin+mcpRoute, "idle_hours", 720, "outcome", "active")
	})
	return a.active.Load(), nil
}

func (h *Handler) enableOrigin(w *response, r *http.Request, log *slog.Logger, body []byte) {
	started := h.Now()
	previous := ""
	if h.oauth != nil {
		previous = h.oauth.origin
	}
	activationLog := log.With("body_bytes", len(body), "previous_origin", previous)
	log = activationLog.With("source", "portal", "expected_origin", "matching_https_browser_origin")
	reject := func(status int, code, stage, cause string) {
		level, event, outcome := slog.LevelWarn, "portal.oauth_origin_rejected", "rejected"
		if status >= 500 {
			level, event, outcome = slog.LevelError, "portal.oauth_origin_failed", "failed"
		}
		if code == "oauth_origin_save_uncertain" {
			outcome = "uncertain"
		}
		log.Log(r.Context(), level, event, "status", status, "stage", stage, "cause", cause, "outcome", outcome,
			"visible", h.ClientKeys != nil && h.ClientKeys.Current().MCPOAuth.Origin != "", "duration_ms", h.Now().Sub(started).Milliseconds())
		writeJSON(w, status, map[string]string{"error": code})
	}
	var input struct {
		Origin string `json:"origin"`
	}
	if r.URL.RawPath != "" || r.URL.ForceQuery || len(r.Header.Values(portalOperationHeader)) != 1 ||
		decodeInferenceInput(body, &input, "origin") != nil || !config.CanonicalHTTPSOrigin(input.Origin) {
		reject(400, "invalid_origin", "validate", "invalid_request")
		return
	}
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	if len(origins) != 1 || origins[0] != input.Origin || "https://"+r.Host != input.Origin ||
		len(sites) > 1 || len(sites) == 1 && sites[0] != "same-origin" {
		reject(403, "origin_mismatch", "validate", "browser_origin_mismatch")
		return
	}
	log = log.With("issuer", input.Origin, "audience", input.Origin+mcpRoute)
	if h.ClientKeys == nil || (h.oauth == nil && h.activation == nil) {
		reject(503, "oauth_origin_unavailable", "configuration", "oauth_dependencies_unavailable")
		return
	}
	var svc *service.OAuth
	if h.oauth != nil {
		svc = h.oauth.OAuth
	} else {
		svc = h.activation.observer
	}
	err := svc.EnableOrigin(r.Context(), h.ClientKeys, input.Origin)
	var failure *config.ClientKeyError
	if errors.As(err, &failure) && failure.Code != "client_key_save_uncertain" {
		if failure.Code == "client_key_conflict" {
			reject(409, "oauth_origin_conflict", failure.Stage, failure.Cause)
		} else {
			reject(503, "oauth_origin_save_failed", failure.Stage, failure.Cause)
		}
		return
	}
	var observeErr error
	if h.activation != nil {
		h, observeErr = h.activateOAuth(r.Context(), activationLog, "portal")
	} else {
		observeErr = svc.Observe(r.Context(), log)
	}
	if failure != nil {
		reject(503, "oauth_origin_save_uncertain", failure.Stage, failure.Cause)
		return
	}
	if err != nil || observeErr != nil || h.oauth == nil || h.oauth.origin != input.Origin {
		reject(503, "oauth_origin_save_uncertain", "activation", "activation_unconfirmed")
		return
	}
	log.Info("portal.oauth_origin_saved", "stage", "activation", "status", 204, "outcome", "active", "visible", true, "duration_ms", h.Now().Sub(started).Milliseconds())
	w.WriteHeader(204)
}
