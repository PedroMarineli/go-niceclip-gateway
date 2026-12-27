# go-niceclip-gateway ⚡

Microsserviço de **API Gateway, Streaming HTTP 206 (`Range`) e Hub WebSocket em Tempo Real** da **NiceClip v4.0**, escrito em Go 1.22 puro.

## Responsabilidades
- **Rotas REST (`/api/*`):** Gerenciamento completo de Jobs, Lives, Cortes (`clips`), Biblioteca de Assets (`images`/`sounds`), Exportações (`exports`), Cache e Configurações do Sistema (`config` + diagnósticos de LLM e FFmpeg).
- **Streaming de Vídeo HTTP 206 (`/media/*`):** Suporte nativo a `Range: bytes=...`, `HEAD` e `OPTIONS` para reprodução e *seek* instantâneo no navegador e no `flutter-niceclip-studio`.
- **Hub WebSocket (`/api/ws/jobs/{job_id}`):** Conectado ao Redis Pub/Sub (`niceclip:events`) para transmitir o progresso de todos os workers (`go-niceclip-ingest`, `py-niceclip-ai`, `go-niceclip-curator`, `go-niceclip-render`) em tempo real.
- **Observabilidade SRE:** Endpoints `/health/live`, `/health/ready` e `/metrics` (formato Prometheus).

## Segurança (CORS e Autenticação)
- **`CORS_ALLOWED_ORIGINS`**: Lista separada por vírgula de origens permitidas (ex.: `http://localhost:3000,https://studio.niceclip.app`). Quando vazio ou `*`, o gateway responde `Access-Control-Allow-Origin: *` **sem** `Access-Control-Allow-Credentials: true`. Com origens explícitas, ecoa apenas a origem permitida, adiciona `Vary: Origin` e habilita credenciais (configurável via `CORS_ALLOW_CREDENTIALS=true|false`, padrão `true`).
- **`GATEWAY_API_KEY`**: Chave de API (ou múltiplas chaves separadas por vírgula para rotação) aceita em `Authorization: Bearer <token>` ou `X-API-Key: <token>`. Quando configurada, protege rotas administrativas/configuração (`/api/config`, `/api/system/*`, `/api/cache*`) e todos os métodos de mutação (`POST`, `PUT`, `PATCH`, `DELETE`) em `/api/*`.
- **`GATEWAY_AUTH_REQUIRED`**: Quando `true` (ou `1`) e `GATEWAY_API_KEY` não estiver definida, retorna `503 Service Unavailable` nas rotas protegidas (*fail-closed*).