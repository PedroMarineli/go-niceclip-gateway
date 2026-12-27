package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pedro/go-niceclip-gateway/internal/handlers"
	"github.com/pedro/go-niceclip-pkg/broker"
	"github.com/pedro/go-niceclip-pkg/media"
	"github.com/pedro/go-niceclip-pkg/models"
	"github.com/pedro/go-niceclip-pkg/store"
	"github.com/pedro/go-niceclip-pkg/ws"
)

type Server struct {
	store     *store.Store
	broker    *broker.Broker
	wsHub     *ws.Hub
	reqCount  atomic.Uint64
	startTime time.Time
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8000"
	}

	st := store.NewStore(os.Getenv("DATA_DIR"))
	br := broker.NewBroker(os.Getenv("REDIS_ADDR"))
	hub := ws.NewHub()

	srv := &Server{
		store:     st,
		broker:    br,
		wsHub:     hub,
		startTime: time.Now(),
	}

	// Assina eventos do Redis Pub/Sub (e fila em memória) para sincronizar o estado e emitir via WebSocket
	br.SubscribeProgress(func(ev models.JobProgressEvent) {
		st.UpdateJobProgress(ev)
		if ev.Status == models.StatusCompleted || ev.Status == models.StatusFailed || ev.Status == models.StatusTranscribing || strings.Contains(ev.Stage, "Cortes Prontos") {
			// Recarrega do PostgreSQL caso um worker externo tenha atualizado título, vídeo ou adicionado novos clipes
			st.LoadFromDisk()
		}
		hub.Broadcast(ev)
	})

	mux := http.NewServeMux()

	// 1. Probes de Observabilidade e Métricas SRE
	mux.HandleFunc("/health/live", srv.handleLiveness)
	mux.HandleFunc("/health/ready", srv.handleReadiness)
	mux.HandleFunc("/health", srv.handleHealth)
	mux.HandleFunc("/metrics", srv.handleMetrics)

	// 2. Streaming de Mídia HTTP 206 Partial Content (Range)
	mux.HandleFunc("/media/exports/", srv.handleStreamExport)
	mux.HandleFunc("/media/", srv.handleStreamMedia)
	mux.HandleFunc("/static/exports/", srv.handleStreamExport)
	mux.HandleFunc("/static/media/", srv.handleStreamMedia)

	// 3. WebSocket Hub em Tempo Real
	mux.HandleFunc("/api/ws/events", srv.handleGlobalEvents)
	mux.HandleFunc("/api/ws/jobs/", srv.handleWebSocket)
	mux.HandleFunc("/api/system/pipeline", srv.handlePipelineStatus)

	// 4. Rotas REST API (/api/*)
	mux.HandleFunc("/api/jobs/process", srv.handleJobsProcess)
	mux.HandleFunc("/api/jobs", srv.handleJobsRoot)
	mux.HandleFunc("/api/jobs/", srv.handleJobsSubroutes)

	mux.HandleFunc("/api/lives", srv.handleLivesRoot)
	mux.HandleFunc("/api/lives/", srv.handleLivesSubroutes)

	mux.HandleFunc("/api/clips", srv.handleClipsRoot)
	mux.HandleFunc("/api/clips/", srv.handleClipsSubroutes)

	mux.HandleFunc("/api/config", srv.handleConfig)
	mux.HandleFunc("/api/system/diagnostics", srv.handleDiagnostics)
	mux.HandleFunc("/api/system/test-llm", srv.handleTestLLM)
	mux.HandleFunc("/api/system/whisper/preload", srv.handlePreloadWhisper)
	mux.HandleFunc("/api/system/cookies", srv.handleUploadCookies)

	mux.HandleFunc("/api/cache/stats", srv.handleCacheStats)
	mux.HandleFunc("/api/cache", srv.handleClearCache)

	mux.HandleFunc("/api/upload/video", srv.handleUploadVideo)
	mux.HandleFunc("/api/upload/image", srv.handleUploadOverlayImage)
	mux.HandleFunc("/api/assets/upload", srv.handleUploadUserAsset)
	mux.HandleFunc("/api/assets", srv.handleListAssets)
	mux.HandleFunc("/api/assets/", srv.handleDeleteAsset)

	mux.HandleFunc("/api/exports/open-folder", srv.handleOpenExportsFolder)
	mux.HandleFunc("/api/exports", srv.handleListExports)
	mux.HandleFunc("/api/exports/", srv.handleExportsSubroutes)

	handler := srv.corsMiddleware(mux)

	log.Printf("🚀 go-niceclip-gateway v4.0 ouvindo em http://0.0.0.0:%s (DataDir: %s)", port, st.DataDir)
	if err := http.ListenAndServe("0.0.0.0:"+port, handler); err != nil {
		log.Fatalf("Erro fatal no servidor HTTP: %v", err)
	}
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reqCount.Add(1)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Range, Accept-Ranges, Content-Length")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func hostURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost:8000"
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

// ============================================================================
// PROBES & MÉTRICAS SRE
// ============================================================================

func (s *Server) handleLiveness(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":    "alive",
		"service":   "go-niceclip-gateway",
		"timestamp": float64(time.Now().UnixMilli()) / 1000.0,
	})
}

func (s *Server) handleReadiness(w http.ResponseWriter, r *http.Request) {
	testFile := filepath.Join(s.store.DataDir, ".ready_check")
	storageOK := false
	if err := os.WriteFile(testFile, []byte("ok"), 0644); err != nil {
		storageOK = false
	} else {
		storageOK = true
		_ = os.Remove(testFile)
	}
	pgConnected := s.store.IsPostgresConnected()
	redisConnected := s.broker.IsRedisAvailable()
	qLen := s.broker.QueueLength(broker.QueueJobsLegacy) + s.broker.QueueLength(broker.QueueIngest)

	status := http.StatusOK
	if !storageOK || !pgConnected {
		status = http.StatusServiceUnavailable
	}
	pgStatus := "connected"
	if !pgConnected {
		pgStatus = "disconnected"
	}
	redisStatus := "connected"
	if !redisConnected {
		redisStatus = "local_fallback"
	}
	writeJSON(w, status, map[string]interface{}{
		"status":       map[bool]string{true: "ready", false: "degraded"}[status == http.StatusOK],
		"postgres":     pgStatus,
		"storage":      map[bool]string{true: "ok", false: "unwritable"}[storageOK],
		"redis":        redisStatus,
		"queue_length": qLen,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "online",
		"service": "go-niceclip-gateway v4.0",
		"version": "4.0.0",
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	jobsCount := len(s.store.ListJobs())
	clipsCount := len(s.store.ListAllClips())
	qLen := s.broker.QueueLength(broker.QueueJobsLegacy) + s.broker.QueueLength(broker.QueueIngest)
	uptime := time.Since(s.startTime).Seconds()

	fmt.Fprintf(w, "# HELP niceclip_http_requests_total Total de requisicoes HTTP no go-niceclip-gateway\n")
	fmt.Fprintf(w, "# TYPE niceclip_http_requests_total counter\n")
	fmt.Fprintf(w, "niceclip_http_requests_total %d\n", s.reqCount.Load())
	fmt.Fprintf(w, "# HELP niceclip_jobs_total Total de jobs armazenados\n")
	fmt.Fprintf(w, "# TYPE niceclip_jobs_total gauge\n")
	fmt.Fprintf(w, "niceclip_jobs_total %d\n", jobsCount)
	fmt.Fprintf(w, "# HELP niceclip_clips_total Total de cortes virais armazenados\n")
	fmt.Fprintf(w, "# TYPE niceclip_clips_total gauge\n")
	fmt.Fprintf(w, "niceclip_clips_total %d\n", clipsCount)
	fmt.Fprintf(w, "# HELP niceclip_queue_length Profundidade atual da fila de jobs\n")
	fmt.Fprintf(w, "# TYPE niceclip_queue_length gauge\n")
	fmt.Fprintf(w, "niceclip_queue_length %d\n", qLen)
	fmt.Fprintf(w, "# HELP niceclip_uptime_seconds Tempo de atividade do gateway em segundos\n")
	fmt.Fprintf(w, "# TYPE niceclip_uptime_seconds gauge\n")
	fmt.Fprintf(w, "niceclip_uptime_seconds %.2f\n", uptime)
}

// ============================================================================
// STREAMING DE VÍDEO HTTP 206 PARTIAL CONTENT
// ============================================================================

func extractRelativeStreamPath(r *http.Request, prefixes ...string) string {
	pathVal := r.URL.Path
	if r.URL.RawPath != "" {
		pathVal = r.URL.RawPath
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(pathVal, prefix) {
			return strings.TrimPrefix(pathVal, prefix)
		}
	}
	return ""
}

func (s *Server) handleStreamExport(w http.ResponseWriter, r *http.Request) {
	rel := extractRelativeStreamPath(r, "/media/exports/", "/static/exports/")
	target, err := media.FindPublicMediaFileInRoots(rel, []string{s.store.ExportsDir}, nil)
	if err != nil {
		if errors.Is(err, media.ErrInvalidMediaPath) {
			writeError(w, http.StatusBadRequest, "Caminho de exportação inválido")
			return
		}
		writeError(w, http.StatusNotFound, "Arquivo de exportação não encontrado")
		return
	}
	media.StreamVideoFile(w, r, target)
}

func (s *Server) handleStreamMedia(w http.ResponseWriter, r *http.Request) {
	rel := extractRelativeStreamPath(r, "/media/", "/static/media/")
	target, err := media.FindPublicMediaFile(rel, s.store.DataDir, s.store.ExtraMediaPaths())
	if err != nil {
		if errors.Is(err, media.ErrInvalidMediaPath) {
			writeError(w, http.StatusBadRequest, "Caminho de mídia inválido")
			return
		}
		writeError(w, http.StatusNotFound, "Arquivo de mídia não encontrado")
		return
	}
	media.StreamVideoFile(w, r, target)
}

// ============================================================================
// WEBSOCKET HUB (/api/ws/jobs/{job_id})
// ============================================================================

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimPrefix(r.URL.Path, "/api/ws/jobs/")
	jobID = strings.Trim(jobID, "/")
	if jobID == "" {
		http.Error(w, "Missing job_id", http.StatusBadRequest)
		return
	}

	client, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	s.wsHub.Register(jobID, client)
	defer s.wsHub.Unregister(jobID, client)

	// Envia o estado atual imediatamente ao conectar
	if job, ok := s.store.GetJob(jobID); ok {
		ev := models.NewProgressEvent(job.JobID, job.Status, job.Progress, job.Stage, job.Message)
		if b, err := json.Marshal(ev); err == nil {
			_ = client.WriteText(string(b))
		}
	}

	for {
		msg, err := client.ReadText()
		if err != nil {
			break
		}
		if msg == "ping" {
			_ = client.WriteText("pong")
		}
	}
}

// ============================================================================
// MONITORAMENTO GLOBAL (/api/ws/events + /api/system/pipeline)
// ============================================================================

// handleGlobalEvents transmite TODOS os eventos de progresso (jobs + renders) em um único WebSocket.
func (s *Server) handleGlobalEvents(w http.ResponseWriter, r *http.Request) {
	client, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	s.wsHub.Register(ws.GlobalChannel, client)
	defer s.wsHub.Unregister(ws.GlobalChannel, client)
	for {
		msg, err := client.ReadText()
		if err != nil {
			break
		}
		if msg == "ping" {
			_ = client.WriteText(`{"type":"pong"}`)
		}
	}
}

// handlePipelineStatus retorna um snapshot do estado de todo o pipeline de microsserviços.
func (s *Server) handlePipelineStatus(w http.ResponseWriter, r *http.Request) {
	jobs := s.store.ListJobs()
	active := []map[string]interface{}{}
	completed, failed := 0, 0
	for _, j := range jobs {
		switch j.Status {
		case models.StatusCompleted:
			completed++
		case models.StatusFailed:
			failed++
		default:
			active = append(active, map[string]interface{}{
				"job_id":      j.JobID,
				"status":      j.Status,
				"progress":    j.Progress,
				"stage":       j.Stage,
				"message":     j.Message,
				"video_title": j.VideoTitle,
				"updated_at":  j.UpdatedAt,
			})
		}
	}
	clips := s.store.ListAllClips()
	tiers := map[string]int{"S": 0, "A": 0, "B": 0}
	for _, c := range clips {
		tiers[c.Tier]++
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"postgres":   s.store.IsPostgresConnected(),
		"redis":      s.broker.IsRedisAvailable(),
		"ws_clients": s.wsHub.ClientCount(),
		"uptime_sec": time.Since(s.startTime).Seconds(),
		"requests":   s.reqCount.Load(),
		"workers":    s.broker.WorkersAlive("ingest", "ai", "curator", "render"),
		"queues": map[string]int{
			"ingest": s.broker.QueueLength(broker.QueueIngest),
			"ai":     s.broker.QueueLength(broker.QueueAI),
			"curate": s.broker.QueueLength(broker.QueueCurate),
			"render": s.broker.QueueLength(broker.QueueRender),
		},
		"jobs": map[string]interface{}{
			"total":     len(jobs),
			"completed": completed,
			"failed":    failed,
			"active":    active,
		},
		"clips": map[string]interface{}{
			"total": len(clips),
			"tiers": tiers,
		},
	})
}

// ============================================================================
// JOBS & PIPELINE DISPATCH (/api/jobs/*)
// ============================================================================

func (s *Server) handleJobsProcess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var req models.JobProcessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "JSON inválido: "+err.Error())
		return
	}
	if req.VideoURL == "" && req.FilePath == "" {
		writeError(w, http.StatusBadRequest, "É necessário fornecer 'video_url' ou 'file_path'.")
		return
	}

	now := float64(time.Now().UnixMilli()) / 1000.0
	jobID := fmt.Sprintf("job_%x", time.Now().UnixNano()%0xffffffffff)
	hURL := hostURL(r)

	entry := models.JobEntry{
		JobID:         jobID,
		Status:        models.StatusQueued,
		Progress:      0.0,
		Stage:         "Na Fila",
		Message:       "Job registrado no PostgreSQL pelo go-niceclip-gateway...",
		VideoTitle:    "Processamento de Vídeo",
		VideoPath:     req.FilePath,
		VideoURL:      req.VideoURL,
		Clips:         []models.ClipData{},
		CreatedAt:     now,
		UpdatedAt:     now,
		RequestConfig: &req,
	}
	s.store.UpsertJob(entry)

	payload := map[string]interface{}{
		"request_data": req,
		"host_url":     hURL,
	}

	// Enfileira para go-niceclip-ingest
	s.broker.Enqueue(broker.QueueIngest, jobID, payload)
	s.broker.Enqueue(broker.QueueJobsLegacy, jobID, payload)

	writeJSON(w, http.StatusAccepted, entry)
}

func (s *Server) handleJobsRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.store.ListJobs())
}

func (s *Server) handleJobsSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		s.handleJobsRoot(w, r)
		return
	}
	jobID := parts[0]

	// POST /api/jobs/{job_id}/cancel
	if len(parts) == 2 && parts[1] == "cancel" && r.Method == http.MethodPost {
		var body struct {
			Action string `json:"action"` // "cancel" | "stop_live"
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		action := strings.ToLower(strings.TrimSpace(body.Action))
		if action == "" {
			action = "cancel"
		}
		s.broker.PublishCancel(jobID, action)
		if action == "cancel" {
			cancelMsg := "Processamento cancelado pelo usuário."
			if job, ok := s.store.GetJob(jobID); ok {
				job.Status = models.StatusFailed
				job.Stage = "Cancelado"
				job.Message = cancelMsg
				job.Error = &cancelMsg
				job.UpdatedAt = float64(time.Now().Unix())
				s.store.UpsertJob(*job)
			}
			ev := models.NewProgressEvent(jobID, models.StatusFailed, 0, "Cancelado", cancelMsg)
			s.broker.PublishProgress(ev)
		} else {
			ev := models.NewProgressEvent(jobID, models.StatusAnalyzing, 92.0, "Encerrando Live", "Parada solicitada! Consolidando blocos gravados em MP4 único...")
			s.broker.PublishProgress(ev)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success": true,
			"job_id":  jobID,
			"action":  action,
			"message": "Sinal enviado ao worker de ingestão.",
		})
		return
	}

	// POST /api/jobs/{job_id}/clips/{clip_id}/render
	if len(parts) == 4 && parts[1] == "clips" && parts[3] == "render" && r.Method == http.MethodPost {
		s.renderClipHandler(w, r, parts[2])
		return
	}

	// GET /api/jobs/{job_id}/clips
	if len(parts) == 2 && parts[1] == "clips" && r.Method == http.MethodGet {
		job, ok := s.store.GetJob(jobID)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Job %s não encontrado.", jobID))
			return
		}
		if job.Clips == nil {
			writeJSON(w, http.StatusOK, []models.ClipData{})
			return
		}
		writeJSON(w, http.StatusOK, job.Clips)
		return
	}

	// GET /api/jobs/{job_id}
	if len(parts) == 1 && r.Method == http.MethodGet {
		job, ok := s.store.GetJob(jobID)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Job %s não encontrado.", jobID))
			return
		}
		writeJSON(w, http.StatusOK, job)
		return
	}

	writeError(w, http.StatusNotFound, "Rota não encontrada")
}

// ============================================================================
// LIVES CRUD (/api/lives/*)
// ============================================================================

func (s *Server) handleLivesRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.store.ListLives())
}

func (s *Server) handleLivesSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/lives/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		s.handleLivesRoot(w, r)
		return
	}
	jobID := parts[0]

	// PATCH /api/lives/{job_id}/facecam
	if len(parts) == 2 && parts[1] == "facecam" && (r.Method == http.MethodPatch || r.Method == http.MethodPost) {
		var box models.FacecamBox
		if err := json.NewDecoder(r.Body).Decode(&box); err != nil {
			writeError(w, http.StatusBadRequest, "FacecamBox inválida: "+err.Error())
			return
		}
		updatedCount := s.store.UpdateLiveFacecam(jobID, box)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":       true,
			"job_id":        jobID,
			"updated_clips": updatedCount,
			"facecam":       box,
			"message":       fmt.Sprintf("Enquadramento da Facecam aplicado para %d cortes da live!", updatedCount),
		})
		return
	}

	// POST /api/lives/{job_id}/clips
	if len(parts) == 2 && parts[1] == "clips" && r.Method == http.MethodPost {
		var req models.ClipCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		created := s.store.CreateManualClip(jobID, req)
		writeJSON(w, http.StatusCreated, created)
		return
	}

	switch r.Method {
	case http.MethodGet:
		for _, l := range s.store.ListLives() {
			if l.JobID == jobID {
				writeJSON(w, http.StatusOK, l)
				return
			}
		}
		writeError(w, http.StatusNotFound, fmt.Sprintf("Live '%s' não encontrada.", jobID))

	case http.MethodPatch:
		var req models.LiveUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.store.UpdateLive(jobID, req.VideoTitle, req.VideoURL) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Live '%s' não encontrada para edição.", jobID))
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":     true,
			"job_id":      jobID,
			"video_title": req.VideoTitle,
		})

	case http.MethodDelete:
		delClips, delFiles, ok := s.store.DeleteLive(jobID)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Live '%s' não encontrada.", jobID))
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Live '%s', %d cortes e %d arquivos em disco foram excluídos permanentemente.", jobID, delClips, delFiles),
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// ============================================================================
// CLIPS CRUD & RENDER (/api/clips/*)
// ============================================================================

func (s *Server) handleClipsRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.store.ListAllClips())
	case http.MethodPost:
		var req models.ClipCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		created := s.store.CreateManualClip(req.JobID, req)
		writeJSON(w, http.StatusCreated, created)
	default:
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (s *Server) handleClipsSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/clips/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		s.handleClipsRoot(w, r)
		return
	}
	clipID := parts[0]

	if len(parts) == 2 && parts[1] == "render" && r.Method == http.MethodPost {
		s.renderClipHandler(w, r, clipID)
		return
	}

	switch r.Method {
	case http.MethodGet:
		rec, ok := s.store.GetClip(clipID)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Clipe '%s' não encontrado.", clipID))
			return
		}
		writeJSON(w, http.StatusOK, rec.ClipData)

	case http.MethodPatch:
		var req models.ClipUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		updated, ok := s.store.UpdateClip(clipID, req)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Clipe '%s' não encontrado.", clipID))
			return
		}
		writeJSON(w, http.StatusOK, updated)

	case http.MethodDelete:
		if !s.store.DeleteClip(clipID) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Clipe '%s' não encontrado.", clipID))
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Corte '%s' excluído com sucesso.", clipID),
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (s *Server) renderClipHandler(w http.ResponseWriter, r *http.Request, clipID string) {
	rec, ok := s.store.GetClip(clipID)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Clipe '%s' não encontrado no banco de dados PostgreSQL.", clipID))
		return
	}
	var renderReq models.RenderRequest
	if err := json.NewDecoder(r.Body).Decode(&renderReq); err != nil && err != io.EOF {
		writeError(w, http.StatusBadRequest, "Payload de render inválido: "+err.Error())
		return
	}

	if renderReq.RenderEngine == "" {
		cfg := s.store.GetConfig()
		if cfg.Studio.PreferredEncoder != "" {
			renderReq.RenderEngine = cfg.Studio.PreferredEncoder
		}
	}

	renderID := fmt.Sprintf("render_%s_%x", clipID, time.Now().UnixNano()%0xffffff)
	jobID := rec.JobID
	if jobID == "" {
		jobID = rec.ClipData.JobID
	}

	// Modelo Híbrido: Enfileira na fila Redis niceclip:queue:render (progresso 0%->100% via Pub/Sub + WS)
	if s.broker.IsRedisAvailable() {
		payload := map[string]interface{}{
			"render_id":      renderID,
			"clip_id":        clipID,
			"job_id":         jobID,
			"src_video_path": rec.SrcVideoPath,
			"clip_data":      rec.ClipData,
			"render_request": renderReq,
		}
		s.broker.Enqueue(broker.QueueRender, renderID, payload)

		if r.URL.Query().Get("async") == "true" || r.Header.Get("X-Async-Render") == "true" {
			writeJSON(w, http.StatusAccepted, map[string]interface{}{
				"status":     "queued",
				"render_id":  renderID,
				"clip_id":    clipID,
				"job_id":     jobID,
				"ws_channel": fmt.Sprintf("/api/ws/jobs/%s", clipID),
			})
			return
		}

		if res, err := s.broker.WaitRenderResult(renderID, 300); err == nil && res != nil {
			if !res.Success {
				writeError(w, http.StatusInternalServerError, res.Error)
				return
			}
			hURL := hostURL(r)
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"success":         true,
				"render_id":       res.RenderID,
				"clip_id":         res.ClipID,
				"export_filename": res.ExportFilename,
				"export_url":      hURL + res.ExportURL,
				"download_url":    res.ExportURL,
				"full_path":       res.FullPath,
				"duration_sec":    res.DurationSec,
			})
			return
		}
	}

	// Fallback HTTP direto caso o worker também exponha /internal/render
	renderURL := os.Getenv("RENDER_SERVICE_URL")
	if renderURL == "" {
		renderURL = "http://localhost:8001"
	}

	reqBody, _ := json.Marshal(map[string]interface{}{
		"render_id":      renderID,
		"clip_id":        clipID,
		"job_id":         jobID,
		"src_video_path": rec.SrcVideoPath,
		"clip_data":      rec.ClipData,
		"render_request": renderReq,
	})

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Post(renderURL+"/internal/render", "application/json", strings.NewReader(string(reqBody)))
	if err == nil {
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	writeError(w, http.StatusServiceUnavailable, fmt.Sprintf("Serviço go-niceclip-render indisponível (Redis/HTTP %s): %v", renderURL, err))
}

// ============================================================================
// CONFIG, DIAGNÓSTICO & CACHE
// ============================================================================

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.store.GetConfig())
	case http.MethodPatch, http.MethodPost:
		currentCfg := s.store.GetConfig()
		if err := json.NewDecoder(r.Body).Decode(&currentCfg); err != nil {
			writeError(w, http.StatusBadRequest, "Configuração inválida: "+err.Error())
			return
		}
		_ = s.store.SaveConfig(currentCfg)
		writeJSON(w, http.StatusOK, currentCfg)
	default:
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	diag := handlers.RunSystemDiagnostics(s.store.GetConfig(), s.store.MediaDir)
	writeJSON(w, http.StatusOK, diag)
}

func (s *Server) handleTestLLM(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var req models.LLMTestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, handlers.TestLLMConnection(req))
}

func (s *Server) handlePreloadWhisper(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var body struct {
		Model  string `json:"model"`
		Device string `json:"device"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	cfg := s.store.GetConfig()
	if body.Model == "" {
		body.Model = cfg.Whisper.DefaultModel
	}
	if body.Model == "" {
		body.Model = "base"
	}
	if body.Device == "" {
		body.Device = cfg.Whisper.DevicePreference
	}
	preloadID := fmt.Sprintf("preload_whisper_%x", time.Now().UnixNano()%0xffffff)
	s.broker.Enqueue(broker.QueueAI, preloadID, map[string]interface{}{
		"action": "preload_whisper",
		"model":  body.Model,
		"device": body.Device,
	})
	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"success":    true,
		"preload_id": preloadID,
		"model":      body.Model,
		"device":     body.Device,
		"message":    fmt.Sprintf("Solicitação de verificação/download do Faster-Whisper (%s) enviada ao py-niceclip-ai!", body.Model),
	})
}

func (s *Server) handleUploadCookies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	configDir := filepath.Join(s.store.DataDir, "config")
	_ = os.MkdirAll(configDir, 0755)
	cookiesPath := filepath.Join(configDir, "cookies.txt")

	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "Arquivo 'file' ausente")
			return
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := os.WriteFile(cookiesPath, b, 0600); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
			writeError(w, http.StatusBadRequest, "Conteúdo Netscape cookies.txt vazio ou inválido")
			return
		}
		if err := os.WriteFile(cookiesPath, []byte(body.Content), 0600); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	cfg := s.store.GetConfig()
	cfg.YoutubeCookiesPath = &cookiesPath
	_ = s.store.SaveConfig(cfg)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":      true,
		"cookies_path": cookiesPath,
		"message":      "Arquivo cookies.txt salvo no volume e vinculado ao yt-dlp no PostgreSQL!",
	})
}

func (s *Server) handleCacheStats(w http.ResponseWriter, r *http.Request) {
	count, mb, entries := s.store.GetCacheStats()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"total_cached_videos": count,
		"total_size_mb":       mb,
		"entries":             entries,
	})
}

func (s *Server) handleClearCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	count, mb := s.store.ClearDownloadCache()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":       true,
		"cleared_count": count,
		"freed_mb":      mb,
		"message":       fmt.Sprintf("Cache limpo com sucesso! %d arquivos removidos (%.2f MB liberados).", count, mb),
	})
}

// ============================================================================
// ASSETS & OVERLAYS (/api/assets/*, /api/upload/video, /api/upload/image)
// ============================================================================

func (s *Server) handleUploadVideo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "Multipart inválido: "+err.Error())
		return
	}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if part.FormName() != "file" && part.FileName() == "" {
			part.Close()
			continue
		}
		origName := media.CleanBaseName(part.FileName())
		if origName == "" {
			origName = fmt.Sprintf("upload_%d.mp4", time.Now().Unix())
		}
		_ = os.MkdirAll(s.store.MediaDir, 0755)
		targetPath := filepath.Join(s.store.MediaDir, origName)
		out, err := os.Create(targetPath)
		if err != nil {
			part.Close()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		written, copyErr := io.Copy(out, part)
		out.Close()
		part.Close()
		if copyErr != nil {
			writeError(w, http.StatusInternalServerError, copyErr.Error())
			return
		}
		hURL := hostURL(r)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":         true,
			"filename":        origName,
			"file_path":       targetPath,
			"file_size_bytes": written,
			"url":             fmt.Sprintf("%s/media/%s", hURL, origName),
			"relative_url":    fmt.Sprintf("/media/%s", origName),
		})
		return
	}
	writeError(w, http.StatusBadRequest, "Nenhum arquivo de vídeo enviado no campo 'file'")
}

func (s *Server) handleUploadOverlayImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "Falha ao ler multipart form: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "Arquivo 'file' ausente")
		return
	}
	defer file.Close()

	ext := filepath.Ext(header.Filename)
	if ext == "" {
		ext = ".png"
	}
	safeName := fmt.Sprintf("overlay_%d_%x%s", time.Now().UnixMilli(), time.Now().UnixNano()%0xffffff, ext)
	overlaysDir := filepath.Join(s.store.MediaDir, "overlays")
	_ = os.MkdirAll(overlaysDir, 0755)
	targetPath := filepath.Join(overlaysDir, safeName)

	out, err := os.Create(targetPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, _ = io.Copy(out, file)
	out.Close()

	hURL := hostURL(r)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":     true,
		"filename":    safeName,
		"url":         fmt.Sprintf("%s/media/overlays/%s", hURL, safeName),
		"relativeUrl": fmt.Sprintf("/media/overlays/%s", safeName),
	})
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	images, sounds := s.store.ListAssets(hostURL(r))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"images": images,
		"sounds": sounds,
	})
}

func (s *Server) handleUploadUserAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "Arquivo ausente")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	soundExts := map[string]bool{".mp3": true, ".wav": true, ".ogg": true, ".aac": true, ".m4a": true, ".flac": true, ".wma": true}
	assetType := strings.ToLower(r.FormValue("asset_type"))
	if assetType != "image" && assetType != "sound" {
		if soundExts[ext] {
			assetType = "sound"
		} else {
			assetType = "image"
		}
	}

	targetDir := s.store.ImagesDir
	subFolder := "images"
	if assetType == "sound" {
		targetDir = s.store.SoundsDir
		subFolder = "sounds"
	}
	_ = os.MkdirAll(targetDir, 0755)

	safeName := fmt.Sprintf("%d_%x%s", time.Now().UnixMilli(), time.Now().UnixNano()%0xffffff, ext)
	targetPath := filepath.Join(targetDir, safeName)

	out, err := os.Create(targetPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written, _ := io.Copy(out, file)
	out.Close()

	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		stem := strings.TrimSuffix(header.Filename, filepath.Ext(header.Filename))
		name = strings.Title(strings.ReplaceAll(strings.ReplaceAll(stem, "_", " "), "-", " "))
	}

	var dur *float64
	if assetType == "sound" {
		dur = media.GetMediaDuration(targetPath)
	}

	hURL := hostURL(r)
	asset := models.UserAsset{
		ID:            fmt.Sprintf("asset_%x", time.Now().UnixNano()%0xffffffff),
		Name:          name,
		Type:          assetType,
		Filename:      safeName,
		URL:           fmt.Sprintf("%s/media/user_assets/%s/%s", hURL, subFolder, safeName),
		FileSizeBytes: written,
		FileSizeMB:    math.Round((float64(written)/(1024*1024))*100) / 100,
		DurationSec:   dur,
		CreatedAt:     float64(time.Now().Unix()),
	}
	s.store.AddAsset(asset)
	writeJSON(w, http.StatusOK, asset)
}

func (s *Server) handleDeleteAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	assetID := strings.TrimPrefix(r.URL.Path, "/api/assets/")
	assetID = strings.Trim(assetID, "/")
	if !s.store.DeleteAsset(assetID) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Asset '%s' não encontrado.", assetID))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"message": fmt.Sprintf("Asset '%s' excluído com sucesso.", assetID),
	})
}

// ============================================================================
// EXPORTS MANAGER (/api/exports/*)
// ============================================================================

func (s *Server) handleListExports(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	entries, err := os.ReadDir(s.store.ExportsDir)
	if err != nil {
		writeJSON(w, http.StatusOK, []models.ExportItem{})
		return
	}
	var list []models.ExportItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(s.store.ExportsDir, e.Name())
		abs, _ := filepath.Abs(full)
		dur := media.GetMediaDuration(full)
		stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		list = append(list, models.ExportItem{
			ID:            stem,
			Filename:      e.Name(),
			FileSizeBytes: info.Size(),
			FileSizeMB:    math.Round((float64(info.Size())/(1024*1024))*100) / 100,
			CreatedAt:     float64(info.ModTime().Unix()),
			DurationSec:   dur,
			Resolution:    "1080x1920",
			DownloadURL:   "/media/exports/" + e.Name(),
			FullPath:      abs,
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt > list[j].CreatedAt
	})
	if list == nil {
		list = []models.ExportItem{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleOpenExportsFolder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	abs, _ := filepath.Abs(s.store.ExportsDir)
	if runtime.GOOS == "windows" {
		_ = exec.Command("explorer", abs).Start()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"message": "Pasta de exportações aberta.",
	})
}

func (s *Server) handleExportsSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/exports/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		s.handleListExports(w, r)
		return
	}
	filename := filepath.Base(parts[0])
	targetPath := filepath.Join(s.store.ExportsDir, filename)

	if len(parts) == 2 && parts[1] == "open-folder" && r.Method == http.MethodPost {
		if _, err := os.Stat(targetPath); err != nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Exportação '%s' não encontrada.", filename))
			return
		}
		abs, _ := filepath.Abs(targetPath)
		if runtime.GOOS == "windows" {
			_ = exec.Command("explorer", "/select,"+abs).Start()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Arquivo '%s' selecionado no Explorer.", filename),
		})
		return
	}

	if r.Method == http.MethodDelete {
		if _, err := os.Stat(targetPath); err != nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Exportação '%s' não encontrada.", filename))
			return
		}
		_ = os.Remove(targetPath)
		assPath := strings.TrimSuffix(targetPath, filepath.Ext(targetPath)) + ".ass"
		_ = os.Remove(assPath)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Vídeo '%s' excluído com sucesso.", filename),
		})
		return
	}

	writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
}

