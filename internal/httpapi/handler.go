package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/diagnostics"
	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
)

const MaxBodyBytes = 1024 * 1024

type Exporter interface {
	Snapshot(diagnostics.Filter) (diagnostics.Snapshot, error)
}
type Handler struct {
	Service    *service.Service
	Workers    *service.Workers
	Setup      *service.Setup
	Broker     *service.Broker
	Portal     *service.Portal
	Assets     fs.FS
	Authority  *auth.Authority
	Exporter   Exporter
	Logger     *slog.Logger
	Redactor   *diagnostics.Redactor
	ClientKeys *config.ClientKeyFile
	// In production this exact-hash check is installed even when issuing
	// OAuth credentials is disabled, because the store may retain grants.
	CheckOAuthCredential func(context.Context, string) (bool, error)
	ObserveOAuthKeys     func(context.Context, *slog.Logger) error
	Random               io.Reader
	Now                  func() time.Time
	Failed               <-chan struct{}
	mcpHandler           http.Handler
	oauth                *oauthHTTP
	activation           *oauthActivation
}

type response struct {
	http.ResponseWriter
	code                                       int
	body                                       bytes.Buffer
	capture                                    bool
	stream                                     bool
	attempted, written                         int
	writeErr                                   error
	workerID, enrollmentID, controlOperation   string
	conversationID, sessionID, requestRecordID string
	boundaryFailed                             bool
	captureReason                              string
	openAI, mcp                                bool
	now                                        func() time.Time
}

func (w *response) shortDeadline() error {
	if !w.openAI && !w.mcp {
		return nil
	}
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.now().Add(5 * time.Second))
	if w.mcp && errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func (w *response) WriteHeader(code int) {
	if w.code != 0 {
		return
	}
	w.code = code
	if w.mcp {
		w.Header().Set("Cache-Control", "no-store")
	}
	if err := w.shortDeadline(); err != nil {
		w.writeErr = err
		return
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *response) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.WriteHeader(200)
	}
	var n int
	var err error
	if w.openAI || w.mcp {
		err = w.writeErr
		if err == nil {
			err = w.shortDeadline()
		}
	}
	if err == nil {
		n, err = w.ResponseWriter.Write(b)
	}
	w.attempted += len(b)
	w.written += n
	if err != nil {
		w.writeErr = err
	}
	if w.capture {
		w.body.Write(b)
	}
	return n, err
}

func (h *Handler) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	started := h.Now()
	id, err := auth.ID(h.Random)
	if err != nil {
		h.Logger.Error("request.rejected", "cause", "identifier_generation_failed")
		writeJSON(&response{ResponseWriter: out, openAI: chatRoute(r.URL.Path), now: h.Now}, 503, map[string]any{"error": "service_unavailable"})
		return
	}
	out.Header().Set("X-Request-Id", id)
	out.Header().Set("Cache-Control", "no-store")
	if h.Service != nil {
		build := h.Service.Build()
		out.Header().Set(service.ServiceVersionHeader, build.Version)
		if hookRequest(r) {
			out.Header().Set(service.PairedDigestHeader, build.WorkerPackage.SHA256)
		}
	}
	path := r.URL.Path
	if tail, ok := strings.CutPrefix(path, hookWorkerPrefix); ok {
		path = workerPrefix + tail
	}
	route, requestedWorker := routeFor(path)
	hook := hookRequest(r)
	if !hook && (route == managementCheck || route == managementPickup || route == workerOpResult || strings.HasPrefix(route, taskWorkerBase)) {
		route = "unmatched"
	}
	logger := h.Logger.With("request_id", id, "route", route)
	if hook {
		logger = logger.With("worker_protocol", "managed-hook-v1")
	}
	if route == "/api/v1/worker/enroll" || route == "/api/v1/worker/status" {
		if operation := r.Header.Get("X-Muse-Enrollment-Operation"); workerIDPattern.MatchString(operation) {
			logger = logger.With("operation_id", operation)
			if route == "/api/v1/worker/status" {
				logger = logger.With("enrollment_phase", "verify")
			}
			switch attempt := r.Header.Get("X-Muse-Enrollment-Attempt"); attempt {
			case "1", "2", "3":
				logger = logger.With("enrollment_attempt", int(attempt[0]-'0'))
			}
		}
	}
	w := &response{ResponseWriter: out, capture: route != "/api/v1/admin/diagnostics/export" && route != "/api/v1/portal/login", openAI: chatRoute(route), mcp: route == mcpRoute, now: h.Now}
	if isMediaRoute(route) {
		w.capture = false
		w.captureReason = "media_content_omitted"
	}
	if w.mcp {
		w.capture, w.captureReason = false, "mcp_exchange_omitted"
	}
	publicOAuth := publicOAuthRoute(route)
	if route == "/api/v1/portal/login" || publicOAuth || route == oauthConnections || route == oauthDisconnect || route == oauthEnable {
		w.capture, w.captureReason = false, "credentials_omitted"
	}
	oauthRoute := publicOAuth || w.mcp || route == oauthConnections || route == oauthDisconnect || route == oauthEnable
	portalRead := route == oauthConnections || route == oauthDisconnect || route == "/api/v1/portal/settings" || route == "/api/v1/admin/status"
	if oauthRoute || portalRead {
		if h.Service != nil {
			logger = logger.With("version", h.Service.Build().Version)
		}
		if h.activation != nil {
			if active := h.activation.active.Load(); active != nil {
				h = active
			}
		}
	}
	var activationErr error
	activateBeforeAuth := h.activation != nil && (publicOAuth || w.mcp)
	activateAfterAuth := h.activation != nil && portalRead
	if activateBeforeAuth {
		h, activationErr = h.activateOAuth(r.Context(), logger, "shared_config")
	}
	if route == oauthEnable {
		logger = logger.With("input_capture", "credentials_omitted", "attempt", 1)
	}
	oauthRequest := route == oauthEnable || (h.oauth != nil && oauthRoute)
	if oauthRequest && route != oauthEnable {
		logger = logger.With("issuer", h.oauth.origin, "audience", h.oauth.origin+mcpRoute, "attempt", 1)
	}
	role := "unauthenticated"
	portalSessionID := ""
	defer func() {
		logger = logger.With("worker_id", w.workerID, "enrollment_id", w.enrollmentID)
		if w.controlOperation != "" {
			logger = logger.With("operation_id", w.controlOperation)
		}
		if w.requestRecordID != "" {
			logger = logger.With("operation_id", w.requestRecordID, "request_record_id", w.requestRecordID, "conversation_id", w.conversationID, "session_id", w.sessionID)
		}
		outcome, detail := "completed", ""
		if w.boundaryFailed {
			outcome = "uncertain"
		}
		if w.writeErr != nil {
			outcome, detail = "interrupted", w.writeErr.Error()
			logger.Warn("request.write_failed", "cause", "client_write_failed", "attempted_bytes", w.attempted, "written_bytes", w.written)
		}
		captureKind := "full_attempted"
		if !w.capture {
			captureKind = "retained_snapshot_reference"
		}
		if w.stream {
			captureKind = "per_event"
		}
		if w.captureReason != "" {
			captureKind = w.captureReason
		}
		if oauthRequest {
			if w.writeErr != nil {
				detail = "client_write_failed"
			}
			result := outcome
			if w.code >= 500 {
				result = "failed"
			} else if w.code >= 400 {
				result = "rejected"
			}
			logger.Debug("oauth.exchange", "phase", route, "method", r.Method, "role", role, "status", w.code,
				"expected_state", "valid_request", "observed_state", result, "outcome", result, "duration_ms", h.Now().Sub(started).Milliseconds(),
				"response_capture", captureKind, "attempted_bytes", w.attempted, "written_bytes", w.written)
		}
		logger.Debug("request.exchange", "method", r.Method, "role", role, "status", w.code, "response", w.body.String(), "response_capture", captureKind, "outcome", outcome, "write_error", detail, "attempted_bytes", w.attempted, "written_bytes", w.written)
		level := slog.LevelInfo
		if (route == "/api/v1/worker/pull" || route == workerPresenceRoute || route == taskPresenceRoute) && w.code == http.StatusOK && outcome == "completed" {
			level = slog.LevelDebug
		}
		logger.Log(r.Context(), level, "request.completed", "method", r.Method, "role", role, "status", w.code, "outcome", outcome, "duration_ms", h.Now().Sub(started).Milliseconds())
		if action, resource := portalWorkerAction(r.Method, route); portalSessionID != "" && action != "" {
			resourceID := w.enrollmentID
			if resource == "worker" {
				resourceID = requestedWorker
			}
			logger.Info("portal.worker_action", "component", "workers", "action", action, "resource", resource, "resource_id", resourceID,
				"portal_session_id", portalSessionID, "status", w.code, "outcome", outcome, "attempt", 1, "duration_ms", h.Now().Sub(started).Milliseconds())
		}
	}()
	if publicOAuth {
		if activationErr != nil {
			writeJSON(w, 503, map[string]string{"error": "temporarily_unavailable"})
			return
		}
		h.serveOAuth(w, r, logger, route)
		return
	}
	if operation := r.Header.Get("X-Portal-Operation-Id"); operation != "" && !(w.mcp && h.oauth != nil) {
		if !opaqueID.MatchString(operation) {
			writeJSON(w, 400, map[string]any{"error": "invalid_operation_id"})
			return
		}
		logger = logger.With("operation_id", operation, "portal_operation_id", operation)
	}
	// First activation and the serialized enable operation perform their own observation.
	observeKeys := !activateBeforeAuth && !activateAfterAuth && route != oauthEnable
	if observeKeys && h.ObserveOAuthKeys != nil {
		if err := h.ObserveOAuthKeys(r.Context(), logger); err != nil {
			logger.Error("oauth.failed", "phase", "key_observation", "cause", "key_reconciliation_failed", "outcome", "direct_roles_retained")
		}
	} else if observeKeys && h.ClientKeys != nil {
		if err := h.ClientKeys.Refresh(); err != nil {
			failure := err.(*config.ClientKeyError)
			logger.Error("client_key.reload_failed", "stage", failure.Stage, "cause", failure.Cause, "outcome", "retained_last_valid")
		}
	}
	role, clientID := h.Authority.Identity(r.Header.Get("Authorization"))
	if role != "unauthenticated" && !h.checkDirectOAuthNamespace(w, r, logger) {
		return
	}

	if w.mcp && activationErr != nil && role != "client" {
		writeJSON(w, 503, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	if w.mcp && h.oauth != nil {
		var ok bool
		r, role, clientID, ok = h.oauth.mcpIdentity(w, r, logger, role, clientID)
		if !ok {
			return
		}
		if access, authorized := service.OAuthAccessFrom(r.Context()); authorized {
			logger = logger.With("grant_id", access.GrantID, "owner", access.Owner)
		}
	}
	if _, oauthAuthorized := service.OAuthAccessFrom(r.Context()); clientID != "" && !oauthAuthorized {
		logger = logger.With("client_id", clientID)
	}
	if route == "unmatched" {
		if h.portalAsset(w, r, logger) {
			return
		}
		writeJSON(w, 404, map[string]any{"error": "not_found"})
		return
	}
	expectedRole := ""
	if strings.HasPrefix(route, "/api/v1/admin/") {
		expectedRole = "management"
	} else if strings.HasPrefix(route, "/api/v1/portal/") && route != "/api/v1/portal/login" {
		expectedRole = "portal_session"
	} else if strings.HasPrefix(route, "/api/v1/requests") || strings.HasPrefix(route, mediaJobs) || chatRoute(route) || route == mcpRoute {
		expectedRole = "client"
	} else if strings.HasPrefix(route, "/api/v1/worker/") && route != "/api/v1/worker/enroll" {
		expectedRole = "worker"
	}
	browserSession := ""
	cookie := ""
	authorization := r.Header.Get("Authorization")
	hasAuthorization := len(r.Header.Values("Authorization")) != 0
	cookieScope := expectedRole == "portal_session" || (expectedRole == "management" && route != mediaTrials)
	if cookieScope && !hasAuthorization {
		cookie = portalCookieValue(r)
		if route == "/api/v1/portal/logout" && (cookie != "" || r.Header.Get(portalOperationHeader) != "") {
			expectedRole = ""
		} else if cookie != "" && h.Portal != nil {
			if routeAllows(route, r.Method) && r.Method != http.MethodGet && r.Method != http.MethodHead && !allowPortalWrite(w, r, logger) {
				return
			}
			identity, renewed, err := h.Portal.AuthenticateBrowser(r.Context(), logger, cookie)
			if err != nil {
				if identity.ID != "" {
					logger = logger.With("portal_session_id", identity.ID)
				}
				if rejected, ok := err.(*service.PortalError); ok && rejected.Status == 401 {
					logger.Warn("portal.auth_failed", "component", "session", "cause", rejected.Reason, "expected_state", "authenticated",
						"observed_state", "unauthenticated", "outcome", "rejected")
					if route == "/api/v1/portal/session" {
						writeJSON(w, 401, map[string]any{"error": "invalid_session"})
						return
					}
				}
				portalError(w, err)
				return
			}
			if renewed {
				setPortalCookie(w, cookie, int(service.PortalRememberLifetime.Seconds()))
			}
			role = "portal_session"
			browserSession = identity.ID
			portalSessionID = identity.ID
			logger = logger.With("portal_session_id", identity.ID)
		}
	}
	if route == "/api/v1/portal/session" && !hasAuthorization && cookie == "" {
		portalError(w, &service.PortalError{Reason: "invalid_session", Status: 401})
		return
	}
	if route == oauthEnable && (hasAuthorization || len(r.CookiesNamed(portalCookieName)) != 1) {
		logger.Warn("portal.oauth_origin_rejected", "cause", "browser_session_required", "outcome", "rejected")
		writeJSON(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	if route == oauthDisconnect && hasAuthorization && !allowPortalWrite(w, r, logger) {
		return
	}
	var identity workerView
	if expectedRole != "" {
		credential := strings.TrimPrefix(authorization, "Bearer ")
		if route != mcpRoute && role == "unauthenticated" && strings.HasPrefix(authorization, "Bearer ") && strings.HasPrefix(credential, auth.PortalPrefix) && h.Portal != nil {
			identity, err := h.Portal.Authenticate(logger, credential)
			if err != nil {
				logger.Warn("portal.auth_failed", "component", "shell", "cause", err.Error(), "expected_state", "authenticated", "observed_state", "unauthenticated", "outcome", "rejected")
				portalError(w, err)
				return
			}
			role = "portal_session"
			portalSessionID = identity.ID
			logger = logger.With("portal_session_id", identity.ID)
		}
		if route != mcpRoute && role == "unauthenticated" && strings.HasPrefix(authorization, "Bearer ") && strings.HasPrefix(credential, auth.WorkerPrefix) && h.Workers != nil {
			var compatible bool
			r, compatible = h.workerCompatibility(w, r, logger, route)
			if !compatible {
				return
			}
			if route == managementCheck || route == managementPickup || route == workerPullRoute || route == workerPresenceRoute || route == workerUpdateRoute ||
				route == workerOpResult || strings.HasPrefix(route, taskWorkerBase) {
				role = "worker"
			} else {
				record, err := h.Workers.Authenticate(r.Context(), logger, credential)
				w.workerID = record.ID
				if err != nil {
					workerError(w, err)
					return
				}
				role, identity = "worker", viewWorker(record)
			}
		}
		if role != expectedRole && !(expectedRole == "management" && role == "portal_session" && route != mediaTrials) {
			event := "auth.denied"
			if strings.HasPrefix(route, "/api/v1/worker/") || route == "/api/v1/admin/enrollments" || strings.HasPrefix(route, "/api/v1/admin/workers") {
				event = "worker.auth_denied"
			}
			if role == "worker" && strings.HasPrefix(route, "/api/v1/admin/workers/") && requestedWorker != "" && requestedWorker != identity.ID {
				event = "worker.scope_denied"
			}
			logger.Warn(event, "expected_role", expectedRole, "observed_role", role, "authenticated_worker_id", identity.ID, "requested_worker_id", requestedWorker, "reason", "role_not_permitted")
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
	}
	if !routeAllows(route, r.Method) {
		method := routeAllowHeader(route)
		logger.Warn("request.rejected", "reason", "method_not_allowed", "expected_method", method, "observed_method", r.Method)
		w.Header().Set("Allow", method)
		writeJSON(w, 405, map[string]any{"error": "method_not_allowed"})
		return
	}
	if route == mcpRoute {
		h.serveMCP(w, r, logger, clientID)
		return
	}
	if route == workerEnrollRoute {
		var compatible bool
		r, compatible = h.workerCompatibility(w, r, logger, route)
		if !compatible {
			return
		}
	}
	if isMediaRoute(route) {
		h.serveMedia(w, r, logger, route, requestedWorker, clientID, identity.ID)
		return
	}
	if requireControlJSON(route, r.Method) && !hasJSONContentType(r) {
		if lane := adminControlLane(route); lane != "" {
			w.workerID = requestedWorker
			workerControlError(w, logger, lane, inference.Reject("json_content_type_required", 415, "expected_content_type", "application/json"))
			return
		}
		logger.Warn("request.rejected", "reason", "json_content_type_required", "expected_content_type", "application/json")
		writeJSON(w, 415, map[string]any{"error": "json_content_type_required"})
		return
	}
	limit := controlBodyLimit(route)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			logger.Warn("request.rejected", "reason", "body_too_large", "max_bytes", limit)
			writeJSON(w, 413, map[string]any{"error": "body_too_large"})
		} else {
			writeJSON(w, 400, map[string]any{"error": "invalid_body"})
		}
		return
	}
	if r.Method == http.MethodGet && len(body) > 0 {
		logger.Warn("request.rejected", "reason", "get_body_unsupported", "omitted_body_bytes", len(body))
		writeJSON(w, 400, map[string]any{"error": "get_body_unsupported"})
		return
	}
	if route != "/api/v1/admin/diagnostics/export" && !adminHistoryRoute(route) &&
		!(r.Method == http.MethodGet && (route == opsRoute || route == tasksRoute)) && r.URL.RawQuery != "" {
		writeJSON(w, 400, map[string]any{"error": "unsupported_query"})
		return
	}
	logger.Debug("request.admitted", "method", r.Method, "role", role, "body_bytes", len(body))
	select {
	case <-h.Failed:
		writeJSON(w, 503, map[string]any{"error": "diagnostics_unavailable"})
		return
	default:
	}
	if activateAfterAuth {
		h, activationErr = h.activateOAuth(r.Context(), logger, "shared_config")
		if activationErr != nil && route != "/api/v1/admin/status" {
			writeJSON(w, 503, map[string]string{"error": "oauth_origin_unavailable"})
			return
		}
		if h.oauth != nil && oauthRoute {
			oauthRequest = true
			logger = logger.With("issuer", h.oauth.origin, "audience", h.oauth.origin+mcpRoute, "attempt", 1)
		}
	}
	switch route {
	case oauthEnable:
		h.enableOrigin(w, r, logger, body)
	case "/api/v1/portal/login", "/api/v1/portal/logout", "/api/v1/portal/session", "/api/v1/portal/settings", "/api/v1/portal/events":
		h.portalRequest(w, r, logger, route, browserSession, body)
	case oauthConnections, oauthDisconnect:
		h.connections(w, r, logger, route, requestedWorker, body)
	case "/api/v1/portal/client-keys":
		h.createClientKey(w, r, logger, body)
	case "/healthz":
		writeJSON(w, 200, map[string]any{"status": "alive"})
	case "/readyz":
		status := h.Service.Status(r.Context(), logger)
		code := 200
		if !status.Ready {
			code = 503
		}
		writeJSON(w, code, map[string]any{"ready": status.Ready, "database": status.Database, "schema_version": status.SchemaVersion})
	case "/api/v1/admin/status":
		status := h.Service.Status(r.Context(), logger)
		names := make(map[string]config.Secret, len(status.Configuration.ClientKeys))
		redactor := diagnostics.NewRedactor(status.Configuration.Secrets())
		for name, key := range status.Configuration.ClientKeys {
			if redactor.Text(name) == name {
				names[name] = key
			}
		}
		status.Configuration.ClientKeys = names
		writeJSON(w, 200, status)
	case "/api/v1/admin/diagnostics/export":
		h.export(w, r, logger)
	case "/api/v1/admin/setup-prompts":
		h.setupRequest(w, r, logger, body)
	case managementCheck, managementPickup:
		h.workerManagement(w, r, logger, route, body)
	case workerUpdateRoute:
		h.workerUpdateRequest(w, r, logger, body)
	case "/v1/models", "/v1/chat/completions":
		h.chatRequest(w, r, logger, clientID, body)
	case "/v1/responses":
		h.responsesRequest(w, r, logger, clientID, body)
	default:
		if adminHistoryRoute(route) || strings.HasPrefix(route, "/api/v1/requests") {
			h.historyRequest(w, r, logger, route, requestedWorker, clientID, body)
		} else if adminControlLane(route) != "" || route == hookPromptRoute {
			h.adminWorkerControl(w, r, logger, route, requestedWorker, body)
		} else if route == workerOpResult || strings.HasPrefix(route, taskWorkerBase) {
			h.workerControlRequest(w, r, logger, route, requestedWorker, body)
		} else if strings.Contains(route, "/experiments") || route == "/api/v1/worker/pull" || strings.HasPrefix(route, "/api/v1/worker/jobs/") {
			h.inferenceRequest(w, r, logger, route, requestedWorker, identity, body)
		} else {
			h.workerRequest(w, r, logger, route, requestedWorker, identity, body)
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	if boundary, ok := w.(*response); ok && boundary.openAI && code >= 400 {
		if object, ok := value.(map[string]any); ok {
			if reason, ok := object["error"].(string); ok {
				value = chatErrorValue(code, reason, "")
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

var opaqueID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

func parseFilter(r *http.Request) (diagnostics.Filter, error) {
	var f diagnostics.Filter
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return f, errors.New("invalid_query")
	}
	for key, v := range values {
		if len(v) != 1 {
			return f, errors.New("duplicate_filter")
		}
		switch key {
		case "since":
			f.Since, err = time.Parse(time.RFC3339Nano, v[0])
		case "until":
			f.Until, err = time.Parse(time.RFC3339Nano, v[0])
		case "request_id":
			if !opaqueID.MatchString(v[0]) {
				return f, errors.New("invalid_identifier")
			}
			f.RequestID = v[0]
		case "operation_id":
			if !opaqueID.MatchString(v[0]) {
				return f, errors.New("invalid_identifier")
			}
			f.OperationID = v[0]
		default:
			return f, errors.New("unsupported_filter")
		}
		if err != nil {
			return f, errors.New("invalid_timestamp")
		}
	}
	if !f.Since.IsZero() && !f.Until.IsZero() && f.Since.After(f.Until) {
		return f, errors.New("invalid_interval")
	}
	return f, nil
}

func (h *Handler) export(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	filter, err := parseFilter(r)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	logger.Debug("diagnostics.export_requested", "since", filter.Since, "until", filter.Until, "request_filter", filter.RequestID, "operation_filter", filter.OperationID)
	snapshot, err := h.Exporter.Snapshot(filter)
	if err != nil {
		logger.Error("diagnostics.export_failed", "cause", "capture_read_failed")
		writeJSON(w, 503, map[string]any{"error": "diagnostics_unavailable"})
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	if err = json.NewEncoder(w).Encode(snapshot.Metadata); err != nil {
		return
	}
	for _, b := range snapshot.Records {
		if _, err = w.Write(b); err != nil {
			return
		}
	}
	logger.Info("diagnostics.export_completed", "snapshot_at", snapshot.Metadata.SnapshotAt, "captures", snapshot.Metadata.Captures, "complete", snapshot.Metadata.Complete, "omissions", snapshot.Metadata.Omissions)
}
