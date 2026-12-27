package main

import (
	"crypto/subtle"
	"net/http"
	"os"
	"path"
	"strings"
)

const (
	corsAllowedMethods = "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS"
	corsAllowedHeaders = "Authorization, Content-Type, X-API-Key, X-Async-Render, Accept, Origin, Range"
	corsExposedHeaders = "Content-Range, Accept-Ranges, Content-Length"
)

// CORSConfig controla a política de CORS do gateway.
type CORSConfig struct {
	AllowAll         bool
	AllowCredentials bool
	allowedOrigins   map[string]struct{}
}

// LoadCORSConfigFromEnv carrega a configuração de CORS das variáveis de ambiente:
//   - CORS_ALLOWED_ORIGINS: lista separada por vírgula de origens permitidas, ou "*" (padrão quando vazio).
//   - CORS_ALLOW_CREDENTIALS: habilita Access-Control-Allow-Credentials quando origens explícitas estão configuradas (padrão: true).
//     Nunca é enviado junto com "*" conforme a especificação Fetch/CORS.
func LoadCORSConfigFromEnv() CORSConfig {
	return ParseCORSConfig(os.Getenv("CORS_ALLOWED_ORIGINS"), os.Getenv("CORS_ALLOW_CREDENTIALS"))
}

// ParseCORSConfig analisa as variáveis de configuração de CORS.
func ParseCORSConfig(allowedOriginsEnv, allowCredentialsEnv string) CORSConfig {
	origins := make(map[string]struct{})
	hasWildcard := false

	for _, raw := range strings.Split(allowedOriginsEnv, ",") {
		o := strings.TrimRight(strings.TrimSpace(raw), "/")
		if o == "" {
			continue
		}
		if o == "*" {
			hasWildcard = true
			continue
		}
		origins[o] = struct{}{}
	}

	if hasWildcard || len(origins) == 0 {
		// Com wildcard "*", Access-Control-Allow-Credentials NÃO pode ser true (violação Fetch/CORS).
		return CORSConfig{
			AllowAll:         true,
			AllowCredentials: false,
		}
	}

	allowCreds := true
	if v := strings.TrimSpace(allowCredentialsEnv); v != "" {
		if strings.EqualFold(v, "false") || v == "0" {
			allowCreds = false
		}
	}

	return CORSConfig{
		AllowAll:         false,
		AllowCredentials: allowCreds,
		allowedOrigins:   origins,
	}
}

func (c CORSConfig) isOriginAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	_, ok := c.allowedOrigins[origin]
	return ok
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reqCount.Add(1)

		origin := strings.TrimSpace(r.Header.Get("Origin"))

		if s.cors.AllowAll {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", corsAllowedMethods)
			w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
			w.Header().Set("Access-Control-Expose-Headers", corsExposedHeaders)

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Add("Vary", "Origin")
		if r.Method == http.MethodOptions {
			w.Header().Add("Vary", "Access-Control-Request-Method")
			w.Header().Add("Vary", "Access-Control-Request-Headers")
		}

		if origin != "" && s.cors.isOriginAllowed(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			if s.cors.AllowCredentials {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Access-Control-Allow-Methods", corsAllowedMethods)
			w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
			w.Header().Set("Access-Control-Expose-Headers", corsExposedHeaders)

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if r.Method == http.MethodOptions {
			if origin != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// AuthConfig controla a autenticação configurável para rotas administrativas,
// de configuração e de mutação do gateway.
type AuthConfig struct {
	Enabled  bool
	Required bool
	keys     []string
}

// LoadAuthConfigFromEnv carrega a configuração de autenticação das variáveis de ambiente:
//   - GATEWAY_API_KEY: chave (ou chaves separadas por vírgula) aceita via "Authorization: Bearer <key>" ou "X-API-Key: <key>".
//   - GATEWAY_AUTH_REQUIRED: quando "true"/"1" e GATEWAY_API_KEY estiver vazia, falha fechado (503) nas rotas protegidas.
func LoadAuthConfigFromEnv() AuthConfig {
	return ParseAuthConfig(os.Getenv("GATEWAY_API_KEY"), os.Getenv("GATEWAY_AUTH_REQUIRED"))
}

// ParseAuthConfig analisa as variáveis de configuração de autenticação.
func ParseAuthConfig(apiKeyEnv, authRequiredEnv string) AuthConfig {
	var keys []string
	for _, raw := range strings.Split(apiKeyEnv, ",") {
		k := strings.TrimSpace(raw)
		if k != "" {
			keys = append(keys, k)
		}
	}

	reqTrim := strings.TrimSpace(authRequiredEnv)
	required := strings.EqualFold(reqTrim, "true") || reqTrim == "1"

	return AuthConfig{
		Enabled:  len(keys) > 0,
		Required: required,
		keys:     keys,
	}
}

func (a AuthConfig) isValidToken(token string) bool {
	if token == "" || len(a.keys) == 0 {
		return false
	}
	tokenBytes := []byte(token)
	matched := 0
	for _, k := range a.keys {
		if subtle.ConstantTimeCompare(tokenBytes, []byte(k)) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

// extractAuthToken extrai a credencial de "Authorization: Bearer <token>" ou "X-API-Key: <token>".
func extractAuthToken(r *http.Request) (token string, provided bool) {
	if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
		const bearerPrefix = "Bearer "
		if len(authHeader) >= len(bearerPrefix) && strings.EqualFold(authHeader[:len(bearerPrefix)], bearerPrefix) {
			tok := strings.TrimSpace(authHeader[len(bearerPrefix):])
			return tok, true
		}
		return "", true
	}

	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return apiKey, true
	}

	return "", false
}

// requiresAuth define se uma requisição exige autenticação:
//   - Preflight OPTIONS e rotas públicas (/health*, /metrics, /media/*, /static/*) não exigem autenticação.
//   - Rotas administrativas, de configuração e de cache (/api/config*, /api/system*, /api/cache*) exigem autenticação em todos os métodos.
//   - Qualquer método de mutação/destrutivo (POST, PUT, PATCH, DELETE, etc.) em /api/* exige autenticação.
func requiresAuth(method, rawPath string) bool {
	if method == http.MethodOptions {
		return false
	}

	cleanPath := path.Clean(rawPath)
	if !strings.HasPrefix(cleanPath, "/api/") && cleanPath != "/api" {
		return false
	}

	if cleanPath == "/api/config" || strings.HasPrefix(cleanPath, "/api/config/") ||
		cleanPath == "/api/system" || strings.HasPrefix(cleanPath, "/api/system/") ||
		cleanPath == "/api/cache" || strings.HasPrefix(cleanPath, "/api/cache/") {
		return true
	}

	return method != http.MethodGet && method != http.MethodHead
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requiresAuth(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		if !s.auth.Enabled {
			if s.auth.Required {
				writeError(w, http.StatusServiceUnavailable, "Autenticação obrigatória habilitada, mas GATEWAY_API_KEY não está configurada.")
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		token, provided := extractAuthToken(r)
		if !provided {
			w.Header().Set("WWW-Authenticate", `Bearer realm="go-niceclip-gateway"`)
			writeError(w, http.StatusUnauthorized, "Autenticação necessária: forneça Authorization: Bearer <token> ou X-API-Key.")
			return
		}

		if !s.auth.isValidToken(token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="go-niceclip-gateway", error="invalid_token"`)
			writeError(w, http.StatusUnauthorized, "Credencial inválida.")
			return
		}

		next.ServeHTTP(w, r)
	})
}
