package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/pedro/go-niceclip-pkg/models"
)

// TestLLMConnection testa a conectividade e mede a latência (ms) com Ollama, Gemini, Groq ou OpenAI.
func TestLLMConnection(req models.LLMTestRequest) models.LLMTestResponse {
	prov := strings.ToLower(strings.TrimSpace(req.Provider))
	// Fallback inteligente para chaves Gemini/Groq/OpenAI caso o provedor tenha vindo como ollama
	if prov == "" || prov == "ollama" {
		if strings.HasPrefix(strings.TrimSpace(req.APIKey), "AIza") || strings.HasPrefix(strings.TrimSpace(req.APIKey), "AQ.") {
			prov = "gemini"
		} else if strings.HasPrefix(strings.TrimSpace(req.APIKey), "gsk_") {
			prov = "groq"
		} else if strings.HasPrefix(strings.TrimSpace(req.APIKey), "sk-") {
			prov = "openai"
		} else if prov == "" {
			prov = "ollama"
		}
	}
	t0 := time.Now()
	client := &http.Client{Timeout: 6 * time.Second}

	switch prov {
	case "none", "offline", "disabled":
		lat := 0.5
		return models.LLMTestResponse{
			Success:   true,
			Provider:  "offline",
			Message:   "Copywriter Heurístico Offline ativo (extrai frases de pico acústico da transcrição sem depender de API externa).",
			LatencyMs: &lat,
		}

	case "ollama":
		baseURL := strings.TrimRight(req.OllamaURL, "/")
		if baseURL == "" {
			baseURL = strings.TrimRight(os.Getenv("OLLAMA_BASE_URL"), "/")
		}
		if baseURL == "" {
			baseURL = "http://host.docker.internal:11434"
		}
		resp, err := client.Get(baseURL + "/api/tags")
		if err != nil && strings.Contains(baseURL, "localhost") {
			altURL := strings.Replace(baseURL, "localhost", "host.docker.internal", 1)
			if r2, e2 := client.Get(altURL + "/api/tags"); e2 == nil {
				resp = r2
				err = nil
				baseURL = altURL
			}
		}
		lat := math.Round(float64(time.Since(t0).Microseconds())/100.0) / 10.0
		if err != nil {
			return models.LLMTestResponse{
				Success:  false,
				Provider: "ollama",
				Message:  fmt.Sprintf("Não foi possível conectar ao Ollama em '%s'. Certifique-se que o Ollama está em execução.", baseURL),
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return models.LLMTestResponse{
				Success:   false,
				Provider:  "ollama",
				Message:   fmt.Sprintf("Ollama respondeu com status %d.", resp.StatusCode),
				LatencyMs: &lat,
			}
		}
		var data struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&data)
		var found []string
		targetFound := req.OllamaModel == ""
		for _, m := range data.Models {
			found = append(found, m.Name)
			if req.OllamaModel != "" && strings.Contains(m.Name, req.OllamaModel) {
				targetFound = true
			}
		}
		msg := fmt.Sprintf("Ollama online! %d modelo(s) encontrado(s).", len(found))
		if !targetFound {
			msg += fmt.Sprintf(" Aviso: Modelo '%s' não encontrado. Use 'ollama pull %s'.", req.OllamaModel, req.OllamaModel)
		}
		return models.LLMTestResponse{
			Success:     true,
			Provider:    "ollama",
			Message:     msg,
			LatencyMs:   &lat,
			ModelsFound: found,
		}

	case "gemini":
		key := req.APIKey
		if key == "" {
			key = os.Getenv("GEMINI_API_KEY")
		}
		if key == "" {
			return models.LLMTestResponse{
				Success:  false,
				Provider: "gemini",
				Message:  "Chave de API do Google Gemini não fornecida.",
			}
		}
		resp, err := client.Get("https://generativelanguage.googleapis.com/v1beta/models?key=" + key)
		lat := math.Round(float64(time.Since(t0).Microseconds())/100.0) / 10.0
		if err != nil {
			return models.LLMTestResponse{
				Success:  false,
				Provider: "gemini",
				Message:  fmt.Sprintf("Erro de conexão com Google Gemini: %v", err),
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var gemModels struct {
				Models []struct {
					Name string `json:"name"`
				} `json:"models"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&gemModels)
			var found []string
			for _, m := range gemModels.Models {
				cleanName := strings.TrimPrefix(m.Name, "models/")
				if strings.Contains(cleanName, "gemini") {
					found = append(found, cleanName)
				}
			}
			msg := "Chave Google Gemini autenticada com sucesso!"
			if len(found) > 0 {
				msg = fmt.Sprintf("Chave Google Gemini autenticada! %d modelo(s) disponíveis.", len(found))
			}
			return models.LLMTestResponse{
				Success:     true,
				Provider:    "gemini",
				Message:     msg,
				LatencyMs:   &lat,
				ModelsFound: found,
			}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return models.LLMTestResponse{
			Success:   false,
			Provider:  "gemini",
			Message:   fmt.Sprintf("Falha de autenticação Gemini (%d): %s", resp.StatusCode, string(body)),
			LatencyMs: &lat,
		}

	case "groq", "openai":
		key := req.APIKey
		if key == "" {
			if prov == "groq" {
				key = os.Getenv("GROQ_API_KEY")
			} else {
				key = os.Getenv("OPENAI_API_KEY")
			}
		}
		if key == "" {
			return models.LLMTestResponse{
				Success:  false,
				Provider: prov,
				Message:  fmt.Sprintf("Chave de API da %s não fornecida.", strings.ToUpper(prov)),
			}
		}
		endpoint := "https://api.openai.com/v1/models"
		if prov == "groq" {
			endpoint = "https://api.groq.com/openai/v1/models"
		}
		httpReq, _ := http.NewRequest(http.MethodGet, endpoint, nil)
		httpReq.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(httpReq)
		lat := math.Round(float64(time.Since(t0).Microseconds())/100.0) / 10.0
		if err != nil {
			return models.LLMTestResponse{
				Success:  false,
				Provider: prov,
				Message:  fmt.Sprintf("Erro de conexão com %s: %v", prov, err),
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return models.LLMTestResponse{
				Success:   true,
				Provider:  prov,
				Message:   fmt.Sprintf("Chave %s validada com sucesso!", strings.ToUpper(prov)),
				LatencyMs: &lat,
			}
		}
		return models.LLMTestResponse{
			Success:   false,
			Provider:  prov,
			Message:   fmt.Sprintf("Falha de autenticação %s (%d).", strings.ToUpper(prov), resp.StatusCode),
			LatencyMs: &lat,
		}
	}

	return models.LLMTestResponse{
		Success:  false,
		Provider: req.Provider,
		Message:  fmt.Sprintf("Provedor '%s' desconhecido.", req.Provider),
	}
}

// RunSystemDiagnostics inspeciona FFmpeg, GPU/CPU, permissões de disco e provedor de LLM.
func RunSystemDiagnostics(cfg models.SystemConfig, mediaDir string) models.SystemDiagnosticsResponse {
	ffmpegInstalled := false
	encoders := []string{}
	recEncoder := "libx264"

	if out, err := exec.Command("ffmpeg", "-encoders").CombinedOutput(); err == nil {
		ffmpegInstalled = true
		text := string(out)
		if strings.Contains(text, "h264_nvenc") {
			encoders = append(encoders, "h264_nvenc (NVIDIA NVENC GPU)")
			recEncoder = "h264_nvenc"
		}
		if strings.Contains(text, "h264_amf") {
			encoders = append(encoders, "h264_amf (AMD Radeon AMF GPU)")
			if recEncoder == "libx264" {
				recEncoder = "h264_amf"
			}
		}
		if strings.Contains(text, "h264_qsv") {
			encoders = append(encoders, "h264_qsv (Intel QuickSync GPU)")
			if recEncoder == "libx264" {
				recEncoder = "h264_qsv"
			}
		}
		if strings.Contains(text, "libx264") {
			encoders = append(encoders, "libx264 (Software CPU)")
		}
	}

	gpuAvail := false
	var gpuName *string
	computeDevice := fmt.Sprintf("CPU (%d threads / Go Runtime)", runtime.NumCPU())
	if out, err := exec.Command("nvidia-smi", "--query-gpu=name", "--format=csv,noheader").Output(); err == nil {
		name := strings.TrimSpace(string(bytes.Split(out, []byte("\n"))[0]))
		if name != "" {
			gpuAvail = true
			gpuName = &name
			computeDevice = fmt.Sprintf("GPU (%s)", name)
		}
	}

	prov := cfg.LLM.Provider
	if prov == "" {
		prov = "ollama"
	}
	var apiKey string
	switch prov {
	case "gemini":
		if cfg.LLM.GeminiAPIKey != nil {
			apiKey = *cfg.LLM.GeminiAPIKey
		}
	case "groq":
		if cfg.LLM.GroqAPIKey != nil {
			apiKey = *cfg.LLM.GroqAPIKey
		}
	case "openai":
		if cfg.LLM.OpenAIAPIKey != nil {
			apiKey = *cfg.LLM.OpenAIAPIKey
		}
	}

	llmRes := TestLLMConnection(models.LLMTestRequest{
		Provider:    prov,
		OllamaURL:   cfg.LLM.OllamaURL,
		OllamaModel: cfg.LLM.OllamaModel,
		APIKey:      apiKey,
	})

	writable := false
	testFile := filepath.Join(mediaDir, ".write_test")
	if err := os.WriteFile(testFile, []byte("ok"), 0644); err == nil {
		writable = true
		_ = os.Remove(testFile)
	}

	msg := llmRes.Message
	return models.SystemDiagnosticsResponse{
		Status:                 "ok",
		BackendOnline:          true,
		GPUAvailable:           gpuAvail,
		GPUDeviceName:          gpuName,
		ComputeDevice:          computeDevice,
		FFmpegInstalled:        ffmpegInstalled,
		FFmpegEncoders:         encoders,
		RecommendedEncoder:     recEncoder,
		FasterWhisperAvailable: true,
		ActiveLLMProvider:      prov,
		LLMOnline:              llmRes.Success,
		LLMMessage:             &msg,
		MediaDirWritable:       writable,
	}
}

