package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pedro/go-niceclip-pkg/models"
	"github.com/pedro/go-niceclip-pkg/store"
)

func newTestStreamServer(t *testing.T) (*Server, string, string) {
	t.Helper()

	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	mediaDir := filepath.Join(dataDir, "media")
	exportsDir := filepath.Join(dataDir, "exports")
	cacheDir := filepath.Join(dataDir, "cache")
	overlaysDir := filepath.Join(mediaDir, "overlays")

	for _, d := range []string{mediaDir, exportsDir, cacheDir, overlaysDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("falha ao criar diretório %s: %v", d, err)
		}
	}

	outsideSecret := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("SECRET_DO_NOT_LEAK"), 0600); err != nil {
		t.Fatalf("falha ao criar arquivo secreto externo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "sample.mp4"), []byte("MP4_SAMPLE_CONTENT"), 0644); err != nil {
		t.Fatalf("falha ao criar sample.mp4: %v", err)
	}
	if err := os.WriteFile(filepath.Join(overlaysDir, "badge.png"), []byte("PNG_OVERLAY_CONTENT"), 0644); err != nil {
		t.Fatalf("falha ao criar badge.png: %v", err)
	}
	if err := os.WriteFile(filepath.Join(exportsDir, "clip_01.mp4"), []byte("EXPORT_CLIP_CONTENT"), 0644); err != nil {
		t.Fatalf("falha ao criar clip_01.mp4: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(mediaDir, "evil_link.mp4")); err != nil {
		t.Fatalf("falha ao criar symlink externo em media: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(exportsDir, "evil_export.mp4")); err != nil {
		t.Fatalf("falha ao criar symlink externo em exports: %v", err)
	}

	st := &store.Store{
		DataDir:    dataDir,
		MediaDir:   mediaDir,
		CacheDir:   cacheDir,
		ExportsDir: exportsDir,
		Jobs: map[string]*models.JobEntry{
			"job_poisoned": {
				JobID:     "job_poisoned",
				VideoPath: outsideSecret,
			},
		},
		Clips: make(map[string]*store.ClipRecord),
	}

	return &Server{store: st}, dataDir, outsideSecret
}

func TestStreamHandlers_AllowValidMediaAndExports(t *testing.T) {
	srv, _, _ := newTestStreamServer(t)

	tests := []struct {
		name     string
		target   string
		handler  http.HandlerFunc
		wantBody string
	}{
		{
			name:     "media file",
			target:   "/media/sample.mp4",
			handler:  srv.handleStreamMedia,
			wantBody: "MP4_SAMPLE_CONTENT",
		},
		{
			name:     "static media overlay",
			target:   "/static/media/overlays/badge.png",
			handler:  srv.handleStreamMedia,
			wantBody: "PNG_OVERLAY_CONTENT",
		},
		{
			name:     "media export",
			target:   "/media/exports/clip_01.mp4",
			handler:  srv.handleStreamExport,
			wantBody: "EXPORT_CLIP_CONTENT",
		},
		{
			name:     "static export",
			target:   "/static/exports/clip_01.mp4",
			handler:  srv.handleStreamExport,
			wantBody: "EXPORT_CLIP_CONTENT",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			rec := httptest.NewRecorder()
			tc.handler(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("esperava 200 OK para %s, obteve %d (%s)", tc.target, rec.Code, rec.Body.String())
			}
			if rec.Body.String() != tc.wantBody {
				t.Fatalf("conteúdo inesperado para %s: %q", tc.target, rec.Body.String())
			}
		})
	}
}

func TestStreamHandlers_RejectTraversalPayloads(t *testing.T) {
	srv, _, _ := newTestStreamServer(t)

	cases := []struct {
		name    string
		target  string
		handler http.HandlerFunc
	}{
		{name: "media encoded /etc/passwd", target: "/media/%2Fetc%2Fpasswd", handler: srv.handleStreamMedia},
		{name: "media double-encoded /etc/passwd", target: "/media/%252Fetc%252Fpasswd", handler: srv.handleStreamMedia},
		{name: "media dotdot slash", target: "/media/../../secret.txt", handler: srv.handleStreamMedia},
		{name: "media encoded dotdot", target: "/media/..%2F..%2Fsecret.txt", handler: srv.handleStreamMedia},
		{name: "media double-encoded dotdot", target: "/media/..%252F..%252Fsecret.txt", handler: srv.handleStreamMedia},
		{name: "media backslash traversal", target: "/media/..%5C..%5Csecret.txt", handler: srv.handleStreamMedia},
		{name: "media null byte", target: "/media/sample.mp4%00.png", handler: srv.handleStreamMedia},
		{name: "media external symlink", target: "/media/evil_link.mp4", handler: srv.handleStreamMedia},
		{name: "static media encoded dotdot", target: "/static/media/..%2F..%2Fsecret.txt", handler: srv.handleStreamMedia},
		{name: "exports encoded /etc/passwd", target: "/media/exports/%2Fetc%2Fpasswd", handler: srv.handleStreamExport},
		{name: "exports dotdot traversal", target: "/media/exports/../../secret.txt", handler: srv.handleStreamExport},
		{name: "exports encoded dotdot", target: "/media/exports/..%2F..%2Fsecret.txt", handler: srv.handleStreamExport},
		{name: "exports external symlink", target: "/media/exports/evil_export.mp4", handler: srv.handleStreamExport},
		{name: "static exports encoded /etc/passwd", target: "/static/exports/%2Fetc%2Fpasswd", handler: srv.handleStreamExport},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			rec := httptest.NewRecorder()
			tc.handler(rec, req)

			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
				t.Fatalf("esperava 400 ou 404 para %s, obteve %d (%s)", tc.target, rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("esperava 400 Bad Request para tentativa de traversal %s, obteve %d", tc.target, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "SECRET_DO_NOT_LEAK") || strings.Contains(rec.Body.String(), "root:") {
				t.Fatalf("vazamento de arquivo sensível detectado em %s: %s", tc.target, rec.Body.String())
			}
		})
	}
}

func TestStreamHandlers_NotFoundAndPoisonedExtraPathBlocked(t *testing.T) {
	srv, _, _ := newTestStreamServer(t)

	// Poisoned Job VideoPath fora de DataDir não pode ser acessado via /media/secret.txt
	req := httptest.NewRequest(http.MethodGet, "/media/secret.txt", nil)
	rec := httptest.NewRecorder()
	srv.handleStreamMedia(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("esperava 404 Not Found para extraPath externo, obteve %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET_DO_NOT_LEAK") {
		t.Fatalf("vazamento via extraPaths externo detectado")
	}

	// /media/exports/ não deve servir arquivos fora de ExportsDir (ex: sample.mp4 está só em MediaDir)
	req2 := httptest.NewRequest(http.MethodGet, "/media/exports/sample.mp4", nil)
	rec2 := httptest.NewRecorder()
	srv.handleStreamExport(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("esperava 404 Not Found ao pedir arquivo de media na rota exports, obteve %d", rec2.Code)
	}
}

func TestStreamMux_BlocksTraversalThroughServeMux(t *testing.T) {
	srv, _, _ := newTestStreamServer(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/media/exports/", srv.handleStreamExport)
	mux.HandleFunc("/media/", srv.handleStreamMedia)
	mux.HandleFunc("/static/exports/", srv.handleStreamExport)
	mux.HandleFunc("/static/media/", srv.handleStreamMedia)

	// Payloads que passam pelo http.ServeMux sem redirect (double-encoding e backslashes no Linux)
	muxAttacks := []string{
		"/media/%252Fetc%252Fpasswd",
		"/media/..%252F..%252Fsecret.txt",
		"/media/..%5C..%5Csecret.txt",
		"/media/evil_link.mp4",
		"/media/exports/..%5C..%5Csecret.txt",
		"/media/exports/evil_export.mp4",
		"/static/media/%252Fetc%252Fpasswd",
		"/static/exports/..%252F..%252Fsecret.txt",
	}

	for _, target := range muxAttacks {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("esperava 400 Bad Request via ServeMux para %s, obteve %d (%s)", target, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "SECRET_DO_NOT_LEAK") || strings.Contains(rec.Body.String(), "root:") {
				t.Fatalf("vazamento detectado via ServeMux em %s", target)
			}
		})
	}
}
