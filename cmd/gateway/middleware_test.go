package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pedro/go-niceclip-pkg/broker"
	"github.com/pedro/go-niceclip-pkg/models"
	"github.com/pedro/go-niceclip-pkg/store"
	"github.com/pedro/go-niceclip-pkg/ws"
)

func newOKHandler(called *bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if called != nil {
			*called = true
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
}

func newTestServer(t *testing.T, corsCfg CORSConfig, authCfg AuthConfig) *Server {
	t.Helper()
	tmpDir := t.TempDir()
	st := &store.Store{
		DataDir:    tmpDir,
		MediaDir:   tmpDir,
		CacheDir:   tmpDir,
		ExportsDir: tmpDir,
		AssetsDir:  tmpDir,
		ImagesDir:  tmpDir,
		SoundsDir:  tmpDir,
		Jobs:       make(map[string]*models.JobEntry),
		Clips:      make(map[string]*store.ClipRecord),
		Assets:     make(map[string]models.UserAsset),
		Config:     models.DefaultSystemConfig(),
	}
	return &Server{
		store:     st,
		broker:    broker.NewBroker(""),
		wsHub:     ws.NewHub(),
		cors:      corsCfg,
		auth:      authCfg,
		startTime: time.Now(),
	}
}

func hasHeaderValue(values []string, want string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

// ============================================================================
// TESTES DE CORS
// ============================================================================

func TestCORSWildcardOmitsAllowCredentials(t *testing.T) {
	cases := []struct {
		name             string
		allowedOrigins   string
		allowCredentials string
	}{
		{name: "empty_default_wildcard", allowedOrigins: "", allowCredentials: ""},
		{name: "explicit_wildcard", allowedOrigins: "*", allowCredentials: ""},
		{name: "wildcard_ignores_allow_credentials_true", allowedOrigins: "*", allowCredentials: "true"},
		{name: "mixed_wildcard_and_origin_forces_wildcard", allowedOrigins: "http://localhost:3000, *", allowCredentials: "true"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{cors: ParseCORSConfig(tc.allowedOrigins, tc.allowCredentials)}
			var called bool
			h := srv.corsMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			req.Header.Set("Origin", "https://example.com")
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if !called {
				t.Fatalf("expected inner handler to be called")
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "*")
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Fatalf("Access-Control-Allow-Credentials = %q, want empty when using wildcard '*'", got)
			}
		})
	}
}

func TestCORSAllowedOriginsAllowlist(t *testing.T) {
	corsCfg := ParseCORSConfig("http://localhost:3000/, https://studio.niceclip.app", "")
	srv := &Server{cors: corsCfg}

	t.Run("allowed_origin_echoed_with_credentials_and_vary", func(t *testing.T) {
		var called bool
		h := srv.corsMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || !called {
			t.Fatalf("status=%d called=%v, want 200 and called=true", rec.Code, called)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "http://localhost:3000")
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want %q", got, "true")
		}
		if !hasHeaderValue(rec.Header().Values("Vary"), "Origin") {
			t.Fatalf("expected Vary header to include Origin, got %v", rec.Header().Values("Vary"))
		}
		allowHeaders := rec.Header().Get("Access-Control-Allow-Headers")
		if !strings.Contains(allowHeaders, "Authorization") || !strings.Contains(allowHeaders, "X-API-Key") {
			t.Fatalf("Access-Control-Allow-Headers = %q, expected Authorization and X-API-Key", allowHeaders)
		}
	})

	t.Run("allowed_origin_with_credentials_disabled", func(t *testing.T) {
		srvNoCreds := &Server{cors: ParseCORSConfig("https://studio.niceclip.app", "false")}
		h := srvNoCreds.corsMiddleware(newOKHandler(nil))

		req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
		req.Header.Set("Origin", "https://studio.niceclip.app")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://studio.niceclip.app" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "https://studio.niceclip.app")
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want empty", got)
		}
	})

	t.Run("disallowed_origin_omits_cors_headers", func(t *testing.T) {
		for _, badOrigin := range []string{"https://evil.example", "http://localhost:3000.evil.com"} {
			var called bool
			h := srv.corsMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
			req.Header.Set("Origin", badOrigin)
			rec := httptest.NewRecorder()

			h.ServeHTTP(rec, req)

			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("origin %q: Access-Control-Allow-Origin = %q, want empty", badOrigin, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Fatalf("origin %q: Access-Control-Allow-Credentials = %q, want empty", badOrigin, got)
			}
			if !hasHeaderValue(rec.Header().Values("Vary"), "Origin") {
				t.Fatalf("origin %q: expected Vary: Origin, got %v", badOrigin, rec.Header().Values("Vary"))
			}
		}
	})

	t.Run("preflight_options_allowed_origin", func(t *testing.T) {
		var called bool
		h := srv.corsMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodOptions, "/api/config", nil)
		req.Header.Set("Origin", "https://studio.niceclip.app")
		req.Header.Set("Access-Control-Request-Method", "PATCH")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
		}
		if called {
			t.Fatalf("inner handler must not be called on preflight OPTIONS")
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://studio.niceclip.app" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, "https://studio.niceclip.app")
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want %q", got, "true")
		}
		if !hasHeaderValue(rec.Header().Values("Vary"), "Origin") {
			t.Fatalf("expected Vary: Origin on preflight, got %v", rec.Header().Values("Vary"))
		}
	})

	t.Run("preflight_options_disallowed_origin_returns_403", func(t *testing.T) {
		var called bool
		h := srv.corsMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodOptions, "/api/config", nil)
		req.Header.Set("Origin", "https://attacker.invalid")
		req.Header.Set("Access-Control-Request-Method", "PATCH")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
		}
		if called {
			t.Fatalf("inner handler must not be called on disallowed preflight OPTIONS")
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want empty", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want empty", got)
		}
	})

	t.Run("preflight_options_wildcard_mode", func(t *testing.T) {
		srvWildcard := &Server{cors: ParseCORSConfig("*", "")}
		var called bool
		h := srvWildcard.corsMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodOptions, "/api/config", nil)
		req.Header.Set("Origin", "https://any.example")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent || called {
			t.Fatalf("status=%d called=%v, want 204 and called=false", rec.Code, called)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want '*'", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want empty", got)
		}
	})
}

func TestLoadCORSConfigFromEnv(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://app.niceclip.dev, http://localhost:3000")
	t.Setenv("CORS_ALLOW_CREDENTIALS", "true")

	cfg := LoadCORSConfigFromEnv()
	if cfg.AllowAll {
		t.Fatalf("expected AllowAll=false when CORS_ALLOWED_ORIGINS is set")
	}
	if !cfg.AllowCredentials {
		t.Fatalf("expected AllowCredentials=true")
	}
	if !cfg.isOriginAllowed("https://app.niceclip.dev") || !cfg.isOriginAllowed("http://localhost:3000") {
		t.Fatalf("expected configured origins to be allowed")
	}
	if cfg.isOriginAllowed("https://other.example") {
		t.Fatalf("expected unconfigured origin to be denied")
	}
}

// ============================================================================
// TESTES DE AUTENTICAÇÃO
// ============================================================================

func TestAuthMiddlewareProtectedRoutes(t *testing.T) {
	const secretKey = "super-secret-gateway-key-123"
	srv := &Server{auth: ParseAuthConfig(secretKey, "")}

	protectedEndpoints := []struct {
		method string
		target string
	}{
		// Rotas explicitamente citadas na issue #4
		{http.MethodPatch, "/api/config"},
		{http.MethodGet, "/api/config"},
		{http.MethodPost, "/api/config"},
		{http.MethodPost, "/api/system/cookies"},
		{http.MethodDelete, "/api/cache"},
		{http.MethodGet, "/api/cache/stats"},
		{http.MethodDelete, "/api/lives/live_123"},
		{http.MethodDelete, "/api/assets/asset_456"},
		{http.MethodPost, "/api/exports/open-folder"},
		// Outras rotas administrativas e de mutação
		{http.MethodPost, "/api/exports/clip.mp4/open-folder"},
		{http.MethodDelete, "/api/exports/clip.mp4"},
		{http.MethodGet, "/api/system/diagnostics"},
		{http.MethodPost, "/api/system/test-llm"},
		{http.MethodPost, "/api/system/whisper/preload"},
		{http.MethodGet, "/api/system/pipeline"},
		{http.MethodPost, "/api/jobs/process"},
		{http.MethodPost, "/api/jobs/job_1/cancel"},
		{http.MethodPost, "/api/jobs/job_1/clips/c1/render"},
		{http.MethodPatch, "/api/lives/live_123"},
		{http.MethodPatch, "/api/lives/live_123/facecam"},
		{http.MethodPost, "/api/lives/live_123/clips"},
		{http.MethodPost, "/api/clips"},
		{http.MethodPatch, "/api/clips/clip_1"},
		{http.MethodDelete, "/api/clips/clip_1"},
		{http.MethodPost, "/api/clips/clip_1/render"},
		{http.MethodPost, "/api/upload/video"},
		{http.MethodPost, "/api/upload/image"},
		{http.MethodPost, "/api/assets/upload"},
		// Tentativas de bypass via path traversal
		{http.MethodGet, "/api/jobs/../config"},
		{http.MethodDelete, "/api/jobs/../cache"},
	}

	for _, ep := range protectedEndpoints {
		name := ep.method + "_" + ep.target

		t.Run(name+"_no_token_returns_401", func(t *testing.T) {
			var called bool
			h := srv.authMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(ep.method, ep.target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s: status = %d, want 401", ep.method, ep.target, rec.Code)
			}
			if called {
				t.Fatalf("%s %s: inner handler must not be called without auth", ep.method, ep.target)
			}
			if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Bearer") {
				t.Fatalf("%s %s: WWW-Authenticate = %q, expected Bearer challenge", ep.method, ep.target, got)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["detail"] == "" {
				t.Fatalf("%s %s: expected JSON detail error, got %q", ep.method, ep.target, rec.Body.String())
			}
		})

		t.Run(name+"_invalid_token_returns_401", func(t *testing.T) {
			var called bool
			h := srv.authMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(ep.method, ep.target, nil)
			req.Header.Set("Authorization", "Bearer wrong-token")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized || called {
				t.Fatalf("%s %s: status=%d called=%v, want 401 and called=false", ep.method, ep.target, rec.Code, called)
			}
			if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "invalid_token") {
				t.Fatalf("%s %s: WWW-Authenticate = %q, expected invalid_token", ep.method, ep.target, got)
			}
		})

		t.Run(name+"_valid_bearer_token_allows", func(t *testing.T) {
			var called bool
			h := srv.authMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(ep.method, ep.target, nil)
			req.Header.Set("Authorization", "Bearer "+secretKey)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || !called {
				t.Fatalf("%s %s: status=%d called=%v, want 200 and called=true", ep.method, ep.target, rec.Code, called)
			}
		})
	}
}

func TestAuthMiddlewareTokenFormatsAndKeyRotation(t *testing.T) {
	srv := &Server{auth: ParseAuthConfig("key-primary, key-secondary", "")}

	cases := []struct {
		name       string
		headerName string
		headerVal  string
		wantCode   int
	}{
		{name: "primary_bearer", headerName: "Authorization", headerVal: "Bearer key-primary", wantCode: http.StatusOK},
		{name: "secondary_bearer_rotation", headerName: "Authorization", headerVal: "Bearer key-secondary", wantCode: http.StatusOK},
		{name: "lowercase_bearer_scheme", headerName: "Authorization", headerVal: "bearer key-primary", wantCode: http.StatusOK},
		{name: "x_api_key_header", headerName: "X-API-Key", headerVal: "key-secondary", wantCode: http.StatusOK},
		{name: "empty_bearer_token", headerName: "Authorization", headerVal: "Bearer ", wantCode: http.StatusUnauthorized},
		{name: "unsupported_basic_scheme", headerName: "Authorization", headerVal: "Basic dXNlcjpwYXNz", wantCode: http.StatusUnauthorized},
		{name: "wrong_x_api_key", headerName: "X-API-Key", headerVal: "key-invalid", wantCode: http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			h := srv.authMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(http.MethodDelete, "/api/cache", nil)
			req.Header.Set(tc.headerName, tc.headerVal)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			wantCalled := tc.wantCode == http.StatusOK
			if called != wantCalled {
				t.Fatalf("called = %v, want %v", called, wantCalled)
			}
		})
	}
}

func TestAuthMiddlewarePublicAndReadOnlyRoutesRemainAccessible(t *testing.T) {
	srv := &Server{auth: ParseAuthConfig("secret-key", "")}

	publicEndpoints := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/health"},
		{http.MethodGet, "/health/live"},
		{http.MethodGet, "/health/ready"},
		{http.MethodGet, "/metrics"},
		{http.MethodGet, "/media/sample.mp4"},
		{http.MethodHead, "/media/exports/clip.mp4"},
		{http.MethodGet, "/static/media/sample.mp4"},
		{http.MethodGet, "/api/jobs"},
		{http.MethodGet, "/api/jobs/job_1"},
		{http.MethodGet, "/api/lives"},
		{http.MethodGet, "/api/clips"},
		{http.MethodGet, "/api/assets"},
		{http.MethodGet, "/api/exports"},
		{http.MethodOptions, "/api/config"},
	}

	for _, ep := range publicEndpoints {
		t.Run(ep.method+"_"+ep.target, func(t *testing.T) {
			var called bool
			h := srv.authMiddleware(newOKHandler(&called))

			req := httptest.NewRequest(ep.method, ep.target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || !called {
				t.Fatalf("%s %s: status=%d called=%v, want 200 and called=true", ep.method, ep.target, rec.Code, called)
			}
		})
	}
}

func TestAuthEnvConfigurationModes(t *testing.T) {
	t.Run("disabled_when_no_key_and_not_required", func(t *testing.T) {
		t.Setenv("GATEWAY_API_KEY", "")
		t.Setenv("GATEWAY_AUTH_REQUIRED", "")

		srv := &Server{auth: LoadAuthConfigFromEnv()}
		var called bool
		h := srv.authMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodPatch, "/api/config", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || !called {
			t.Fatalf("status=%d called=%v, want 200 and called=true when auth is disabled", rec.Code, called)
		}
	})

	t.Run("fail_closed_503_when_required_without_key", func(t *testing.T) {
		t.Setenv("GATEWAY_API_KEY", "")
		t.Setenv("GATEWAY_AUTH_REQUIRED", "true")

		srv := &Server{auth: LoadAuthConfigFromEnv()}
		var called bool
		h := srv.authMiddleware(newOKHandler(&called))

		req := httptest.NewRequest(http.MethodDelete, "/api/cache", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable || called {
			t.Fatalf("status=%d called=%v, want 503 and called=false when GATEWAY_AUTH_REQUIRED=true without key", rec.Code, called)
		}

		// Probes públicos continuam funcionando mesmo em modo fail-closed.
		healthReq := httptest.NewRequest(http.MethodGet, "/health/live", nil)
		healthRec := httptest.NewRecorder()
		h.ServeHTTP(healthRec, healthReq)
		if healthRec.Code != http.StatusOK {
			t.Fatalf("health status = %d, want 200", healthRec.Code)
		}
	})

	t.Run("enabled_automatically_when_key_set_in_env", func(t *testing.T) {
		t.Setenv("GATEWAY_API_KEY", "env-key-xyz")
		t.Setenv("GATEWAY_AUTH_REQUIRED", "")

		srv := &Server{auth: LoadAuthConfigFromEnv()}
		h := srv.authMiddleware(newOKHandler(nil))

		unauthReq := httptest.NewRequest(http.MethodDelete, "/api/lives/abc", nil)
		unauthRec := httptest.NewRecorder()
		h.ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401", unauthRec.Code)
		}

		authReq := httptest.NewRequest(http.MethodDelete, "/api/lives/abc", nil)
		authReq.Header.Set("Authorization", "Bearer env-key-xyz")
		authRec := httptest.NewRecorder()
		h.ServeHTTP(authRec, authReq)
		if authRec.Code != http.StatusOK {
			t.Fatalf("authenticated status = %d, want 200", authRec.Code)
		}
	})
}

// ============================================================================
// TESTE INTEGRADO DO HANDLER COMPLETO (CORS + AUTH + MUX)
// ============================================================================

func TestServerHandlerCORSAndAuthIntegration(t *testing.T) {
	corsCfg := ParseCORSConfig("http://localhost:3000", "true")
	authCfg := ParseAuthConfig("integration-secret", "")
	srv := newTestServer(t, corsCfg, authCfg)
	handler := srv.handler()

	t.Run("preflight_succeeds_without_auth_header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/config", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Method", "PATCH")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("preflight status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want http://localhost:3000", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
		}
	})

	t.Run("unauthorized_response_still_includes_allowed_cors_headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPatch, "/api/config", strings.NewReader(`{}`))
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want http://localhost:3000", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
		}
	})

	t.Run("sensitive_routes_blocked_without_token_on_real_mux", func(t *testing.T) {
		targets := []struct {
			method string
			path   string
		}{
			{http.MethodPatch, "/api/config"},
			{http.MethodPost, "/api/system/cookies"},
			{http.MethodDelete, "/api/cache"},
			{http.MethodDelete, "/api/lives/live1"},
			{http.MethodDelete, "/api/assets/asset1"},
			{http.MethodPost, "/api/exports/open-folder"},
		}

		for _, tc := range targets {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s: status = %d, want 401", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("authorized_requests_succeed_on_real_mux", func(t *testing.T) {
		// GET /api/config autenticado
		cfgReq := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		cfgReq.Header.Set("Authorization", "Bearer integration-secret")
		cfgReq.Header.Set("Origin", "http://localhost:3000")
		cfgRec := httptest.NewRecorder()
		handler.ServeHTTP(cfgRec, cfgReq)
		if cfgRec.Code != http.StatusOK {
			t.Fatalf("GET /api/config status = %d, want 200", cfgRec.Code)
		}

		// POST /api/exports/open-folder autenticado via X-API-Key
		expReq := httptest.NewRequest(http.MethodPost, "/api/exports/open-folder", nil)
		expReq.Header.Set("X-API-Key", "integration-secret")
		expRec := httptest.NewRecorder()
		handler.ServeHTTP(expRec, expReq)
		if expRec.Code != http.StatusOK {
			t.Fatalf("POST /api/exports/open-folder status = %d, want 200", expRec.Code)
		}

		// GET /health público sem token
		hReq := httptest.NewRequest(http.MethodGet, "/health", nil)
		hRec := httptest.NewRecorder()
		handler.ServeHTTP(hRec, hReq)
		if hRec.Code != http.StatusOK {
			t.Fatalf("GET /health status = %d, want 200", hRec.Code)
		}
	})
}
