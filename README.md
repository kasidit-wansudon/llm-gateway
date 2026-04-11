# llm-gateway

OpenAI-compatible LLM reverse proxy. Manage virtual API keys per team, route to multiple providers, rate limit by token budget, and log every request with cost estimation.

[![Go Version](https://img.shields.io/badge/Go-1.21+-blue)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

## Features

- Drop-in OpenAI-compatible API (`/v1/chat/completions`, `/v1/embeddings`)
- Multi-provider routing: OpenAI, Anthropic, Groq, Ollama
- Virtual API keys: issue per team/project, map to real keys
- Rate limiting: requests/min + tokens/min per key
- SSE streaming passthrough
- Request/response logging with token count + cost
- Usage dashboard and alerts
- Response caching (exact match via go-cache-layer)

## Architecture

```
Client (any OpenAI SDK)
    ↓ POST /v1/chat/completions
llm-gateway
    ├── Authenticate virtual API key
    ├── Check rate limit (RPM + TPM)
    ├── Check response cache
    ├── Route to provider (OpenAI / Anthropic / Groq)
    ├── Stream response back to client
    └── Log: key, model, tokens, cost, latency
```

## Installation

```bash
go install github.com/kasidit-wansudon/llm-gateway/cmd/gateway@latest
```

## Configuration

```yaml
# gateway.yaml
server:
  port: 4141

providers:
  openai:
    api_key: "${OPENAI_API_KEY}"
    base_url: "https://api.openai.com/v1"
  anthropic:
    api_key: "${ANTHROPIC_API_KEY}"
  groq:
    api_key: "${GROQ_API_KEY}"
    base_url: "https://api.groq.com/openai/v1"

routing:
  - model: "gpt-4o"
    provider: openai
  - model: "gpt-4o-mini"
    provider: openai
  - model: "claude-3-5-sonnet"
    provider: anthropic
  - model: "llama-3.3-70b-versatile"
    provider: groq

cache:
  enabled: true
  ttl: 3600

database:
  dsn: "${GATEWAY_DB_DSN}"
```

## Database Schema

```sql
CREATE TABLE virtual_keys (
    id              INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    name            VARCHAR(100) NOT NULL,
    key_hash        VARCHAR(64)  NOT NULL UNIQUE,    -- SHA256 of actual key
    key_prefix      VARCHAR(20)  NOT NULL,            -- e.g. 'vk-abc1...'
    team            VARCHAR(100),
    allowed_models  JSON,                             -- null = all models
    rate_limit_rpm  INT          NOT NULL DEFAULT 60,
    rate_limit_tpm  INT          NOT NULL DEFAULT 100000,
    monthly_budget  DECIMAL(10,2),                   -- USD
    is_active       TINYINT(1)   NOT NULL DEFAULT 1,
    created_at      DATETIME,
    expires_at      DATETIME
) ENGINE=InnoDB;

CREATE TABLE request_logs (
    id              BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    key_id          INT UNSIGNED  NOT NULL,
    provider        VARCHAR(50)   NOT NULL,
    model           VARCHAR(100)  NOT NULL,
    prompt_tokens   INT           NOT NULL DEFAULT 0,
    completion_tokens INT         NOT NULL DEFAULT 0,
    total_tokens    INT           NOT NULL DEFAULT 0,
    cost_usd        DECIMAL(10,6) NOT NULL DEFAULT 0,
    latency_ms      INT,
    status_code     SMALLINT,
    error           VARCHAR(500),
    cached          TINYINT(1)    NOT NULL DEFAULT 0,
    requested_at    DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    INDEX idx_key_date (key_id, requested_at),
    INDEX idx_model (model),
    FOREIGN KEY (key_id) REFERENCES virtual_keys(id)
) ENGINE=InnoDB;

CREATE TABLE monthly_usage (
    id              INT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    key_id          INT UNSIGNED  NOT NULL,
    year_month      CHAR(7)       NOT NULL,   -- '2026-04'
    total_requests  INT           NOT NULL DEFAULT 0,
    total_tokens    INT           NOT NULL DEFAULT 0,
    total_cost_usd  DECIMAL(10,4) NOT NULL DEFAULT 0,
    UNIQUE KEY uq_key_month (key_id, year_month)
) ENGINE=InnoDB;
```

## HTTP API

| Method | Path | Description |
|--------|------|-------------|
| `POST` | `/v1/chat/completions` | OpenAI-compatible chat |
| `POST` | `/v1/embeddings` | OpenAI-compatible embeddings |
| `GET` | `/v1/models` | List available models |
| `GET` | `/admin/keys` | List virtual keys |
| `POST` | `/admin/keys` | Create virtual key |
| `DELETE` | `/admin/keys/{id}` | Revoke key |
| `GET` | `/admin/usage` | Usage stats |
| `GET` | `/admin/usage/{key_id}` | Per-key usage |
| `GET` | `/health` | Health check |

### Create Virtual Key

```json
POST /admin/keys
{
  "name": "frontend-team",
  "team": "frontend",
  "allowed_models": ["gpt-4o-mini", "llama-3.3-70b-versatile"],
  "rate_limit_rpm": 30,
  "rate_limit_tpm": 50000,
  "monthly_budget": 10.00
}

Response:
{
  "key": "vk-abc123xyz...",   // shown ONCE, store immediately
  "id": 1,
  "name": "frontend-team"
}
```

## Project Structure

```
llm-gateway/
├── cmd/gateway/main.go
├── proxy/
│   ├── proxy.go
│   ├── router.go
│   └── stream.go
├── auth/key_manager.go
├── ratelimit/limiter.go
├── logger/request_log.go
├── providers/
│   ├── openai.go
│   ├── anthropic.go
│   └── groq.go
├── cache/cache.go
└── gateway.yaml
```

## Related Projects

- [rag-pipeline](https://github.com/kasidit-wansudon/rag-pipeline)
- [go-cache-layer](https://github.com/kasidit-wansudon/go-cache-layer)
- [chatbot-engine](https://github.com/kasidit-wansudon/chatbot-engine)

## License

MIT
