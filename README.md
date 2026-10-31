# go-niceclip-gateway ⚡

Microsserviço de **API Gateway, Streaming HTTP 206 (`Range`) e Hub WebSocket em Tempo Real** da **NiceClip v4.0**, escrito em Go 1.22 puro.

## Responsabilidades
- **Rotas REST (`/api/*`):** Gerenciamento completo de Jobs, Lives, Cortes (`clips`), Biblioteca de Assets (`images`/`sounds`), Exportações (`exports`), Cache e Configurações do Sistema (`config` + diagnósticos de LLM e FFmpeg).
- **Streaming de Vídeo HTTP 206 (`/media/*`):** Suporte nativo a `Range: bytes=...`, `HEAD` e `OPTIONS` para reprodução e *seek* instantâneo no navegador e no `flutter-niceclip-studio`.
- **Hub WebSocket (`/api/ws/jobs/{job_id}`):** Conectado ao Redis Pub/Sub (`niceclip:events`) para transmitir o progresso de todos os workers (`go-niceclip-ingest`, `py-niceclip-ai`, `go-niceclip-curator`, `go-niceclip-render`) em tempo real.
- **Observabilidade SRE:** Endpoints `/health/live`, `/health/ready` e `/metrics` (formato Prometheus).

