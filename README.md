<p align="center">
  <a href="README.md"><b>🇺🇸 English</b></a> •
  <a href="README.pt-BR.md"><b>🇧🇷 Português (Brasil)</b></a>
</p>

# Anygravity

[![Status](https://img.shields.io/badge/Status-Discontinued-red.svg?style=flat)]()
[![Go Version](https://img.shields.io/badge/Go-1.22+-00ADD8?style=flat&logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg?style=flat)](LICENSE)

> [!CAUTION]
> **Project Discontinued — Account Ban Risk**
>
> This proxy has been **discontinued** and is no longer maintained or recommended for use.
>
> Google updated its Terms of Service enforcement for **Google Antigravity**, explicitly prohibiting proxying or wrapping Antigravity (`agy`) / OAuth credentials through third-party bridges, automated loops, or external agent harnesses (such as Hermes, OpenCode, OpenClaw, etc.). Using this bridge puts your Google / Antigravity account at **high risk of suspension or permanent ban**.
>
> **Recommended alternatives:**
> - Use Google Antigravity directly through the official app/IDE with interactive Google sign-in.
> - For external agents and custom harnesses, use an official **Google AI Studio API key** or **Gemini Enterprise** account.

A lightweight, high-performance bridge written in pure Go (zero external dependencies, zero CGO) that exposes the Google Antigravity CLI (`agy`) as an OpenAI-compatible and Anthropic-compatible API. It allows any coding agent or LLM client (Hermes, Claude Code, Cursor, OpenCode, Aider, etc.) to use your Google Antigravity subscription for inference, tool calling, and multi-agent workflows.

---

## Features

- **Dual Protocol Support:** Compatible with both **OpenAI Chat Completions** (`/v1/chat/completions`) and **Anthropic Messages API** (`/v1/messages`, `/messages`) with full Server-Sent Events (SSE) streaming.
- **Tool Calling & Parser:** Automatic extraction of `<tool_call>` blocks and native function calls into standard client-facing tool schemas.
- **Dynamic Model Discovery:** Automatically queries your local `agy models` catalog and exposes available models via `GET /v1/models`.
- **Effort Mapping:** Standard OpenAI `reasoning_effort` (`low`, `medium`, `high`, `xhigh`) dynamically maps to corresponding Antigravity effort variants.
- **Quota & Usage Monitoring:** Real-time quota monitoring via `GET /v1/usage` for 5-hour and weekly rate limits across model families.
- **Session State & Delta Sync:** Maintains 1:1 conversation continuity in Antigravity Brain by transmitting turn deltas instead of resending full histories.
- **Swarm Pipeline Models:** `swarm:pair` and `swarm:review` chain two models (plan → build, or draft → review), streaming stage 1 as reasoning and stage 2 as the answer. See [Swarm Pipeline Models](#swarm-pipeline-models).
- **Process Isolation:** Runs `agy` instances in dedicated process groups (`setpgid`) with clean process tree cleanup on cancellation or timeout.
- **Ultra-low Footprint:** Consumes ~3 MB RAM, single static binary, pure standard library.

---

## Architecture

```mermaid
flowchart LR
    A["AI Agent / Client<br>(Hermes, Claude Code, Cursor)"] -->|OpenAI /v1/chat/completions<br>or Anthropic /v1/messages| B["Anygravity Go Proxy (:20130)"]
    B -->|STDIN Stream / agy CLI| C["Google Antigravity Backend"]
    C -.->|transcript.jsonl / SSE| B
    B -->|SSE Stream + Tool Calls| A
```

---

## Quick Start

### Build from source

Requires Go 1.22+:

```bash
git clone https://github.com/jocost4/anygravity.git
cd anygravity
go build -o anygravity main.go
./anygravity
```

The proxy starts on `http://127.0.0.1:20130`.

### Run as a systemd service (User Mode)

```bash
./install.sh --user

# Manage service
systemctl --user status anygravity
journalctl --user -u anygravity -f
systemctl --user restart anygravity
```

### Network Binding (LAN & Tailscale)

By default, Anygravity binds only to `127.0.0.1:20130`. You can bind to additional local network or Tailscale addresses using `HOST` / `BIND_ADDR` or `-host` / `-bind` (comma-separated or repeated):

```bash
# Bind to localhost + Tailscale IP(s) (auto-detected)
./anygravity -host 127.0.0.1,tailscale

# Bind to localhost + LAN private IPv4(s) (auto-detected)
./anygravity -host 127.0.0.1,lan

# Bind to specific IPs, interface names, or Tailscale MagicDNS hostname
./anygravity -host 127.0.0.1,192.168.1.50,mybox.tail1234.ts.net
./anygravity -host 127.0.0.1,tailscale0

# Or via environment variables (also supported by ./install.sh)
HOST="127.0.0.1,tailscale" ANYGRAVITY_API_KEY="your-secret" ./install.sh --user
```

> **Security note:** Always set `ANYGRAVITY_API_KEY` when binding to non-loopback addresses (`lan`, `tailscale`, `0.0.0.0`, or specific LAN/Tailscale IPs).

---

## Configuration

### Hermes Agent

Add Anygravity as a custom provider in `~/.hermes/config.yaml`:

```yaml
custom_providers:
  - name: Anygravity (localhost:20130)
    base_url: http://localhost:20130/v1
    api_key: anygravity-local
```

*(Models are discovered automatically via `GET /v1/models`)*.

To set a default model:
```bash
hermes config set model.default gemini-3.8-flash
```

### Claude Code & Anthropic Clients

Point the Anthropic base URL to Anygravity:

```bash
export ANTHROPIC_BASE_URL="http://localhost:20130"
export ANTHROPIC_API_KEY="anygravity-local"
claude
```

### OpenAI Clients / SDK

```bash
export OPENAI_BASE_URL="http://localhost:20130/v1"
export OPENAI_API_KEY="anygravity-local"
```

---

## Supported Models

Anygravity dynamically maps requests to the available models in your local `agy` installation:

| Model ID | Backend Name | Reasoning Effort | Best For |
| :--- | :--- | :--- | :--- |
| `gemini-4-argon` | Gemini 4 Argon | `low`, `medium`, `high` | Frontier reasoning, complex architecture & debugging |
| `gemini-4-hydrogen` | Gemini 4 Hydrogen | `low`, `medium`, `high`, `xhigh` | Fast agentic loops, daily coding & rapid edits |
| `gemini-pro-orchestrator-g1-pro` | Orchestrator (Argon) | Native routing | Multi-agent coordination & task decomposition |
| `gemini-3.8-flash` | Gemini 3.8 Flash | `low`, `medium`, `high` | Everyday high-speed tasks, terminal commands & scripts |
| `claude-opus-5-5` | Claude Opus 5.5 | `low`, `medium`, `high` | Deep analytical writing & system design |
| `claude-sonnet-5-5` | Claude Sonnet 5.5 | `low`, `medium`, `high` | Fast programming & multi-turn coding |
| `gpt-oss-120b` | GPT-OSS 120B | `medium` | Open weights reasoning |

---

## Multi-Account Pool

Pool multiple Google accounts (e.g. personal and organization subscriptions) behind one endpoint. Each account is an isolated agy profile in `~/.anygravity/profiles/<name>` (used as `$HOME` for agy; override the root with `ANYGRAVITY_PROFILES_DIR`).

```bash
./anygravity auth account1     # also: login. Opens agy; sign in with Google once, then exit
./anygravity auth account2
./anygravity accounts          # list profiles
```

> [!WARNING]
> **Fair Use & Terms of Service Disclaimer (Use At Your Own Risk):**  
> Multi-account pooling is provided for legitimate workflows, such as balancing across multiple paid corporate seats or separating personal and organizational accounts.
> 
> Chaining multiple promotional free trials (e.g. Google One AI Premium / Google AI Ultra trials) or automating account rotation to circumvent rate limits and quotas **violates Google's Generative AI Additional Terms of Service and Promotional Trial Policies**. Rapid automated failover from the same machine/IP may trigger automated anti-abuse protections, leading to trial cancellation or account/Google Payments suspension.
> 
> **Anygravity provides this feature for educational and legitimate routing purposes. You are solely responsible for complying with the service terms of your AI providers. Use at your own risk.**
> 
> **How to keep disabled / force legacy mode:**
> - By default, if no profiles exist in `~/.anygravity/profiles/`, Anygravity runs in single-account legacy mode.
> - To explicitly disable the pool even if profile folders exist, set `ANYGRAVITY_DISABLE_POOL=1` or launch with `--disable-pool`.

- Profiles are discovered at startup and every 60s (no restart needed). With **no profiles** (or when disabled), Anygravity runs in legacy single-account mode exactly as before.
- Requests are spread round-robin; a session stays on the account that owns its conversation.
- On a quota/rate-limit (or auth) error the account is parked (`ANYGRAVITY_QUOTA_COOLDOWN`, default `30m`, or the reset hint in the error) and the request fails over to the next healthy account with a **full prompt on a fresh conversation**, since conversation IDs are per-account. If every account is exhausted, non-streaming requests return `429`.
- `GET /v1/accounts` reports each account's availability, remaining quota fraction (most constrained `/usage` bucket) and cooldown; `GET /v1/usage` aggregates per-account windows in pool mode.

## Swarm Pipeline Models

Swarm models are virtual models that run a **2-stage collaborative pipeline** over two real `agy` models. Pick them like any other model; they are listed in `GET /v1/models`, so Hermes, Cursor, OpenCode and other clients show them automatically.

| Model ID (aliases) | Stage 1 → streamed as reasoning | Stage 2 → streamed as content |
| :--- | :--- | :--- |
| `swarm:pair` (`swarm:code`, `swarm:duo`) | `gemini-3.8-flash-high` — **Architect**: analyzes the request, produces an actionable plan | `claude-sonnet-5-5-high` — **Builder**: implements the final answer from the plan |
| `swarm:review` (`swarm:audit`) | `claude-sonnet-5-5-high` — **Implementer**: drafts the solution | `gemini-4-argon-high` — **Reviewer**: deep review, edge cases, verification, corrected final answer |

```bash
curl http://127.0.0.1:20130/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"swarm:pair","stream":true,"messages":[{"role":"user","content":"Write a thread-safe LRU cache in Go"}]}'
```

- **Streaming:** Stage 1 tokens arrive as `reasoning_content` deltas (OpenAI `/v1/chat/completions`) or a `thinking` block with `thinking_delta` (Anthropic `/v1/messages`); Stage 2 tokens arrive as normal `content` / `text_delta`. Stage 1 is buffered and handed to Stage 2 together with the original conversation.
- **Non-streaming:** `choices[0].message.content` holds the Stage 2 answer and `choices[0].message.reasoning_content` the Stage 1 plan (Anthropic: a `thinking` block followed by a `text` block).
- **Resilience:** if Stage 1 fails or returns nothing, Stage 2 runs directly on the original prompt, so the request still succeeds (a short note is added to the reasoning stream).
- **Account pool:** both stages run under the pool's account environment; a quota/auth failure in either stage fails over to the next healthy account (see above).
- **Tool calling:** requests that carry `tools` (agent loops) and auxiliary helper requests (titles, summaries) skip the pipeline and run on the Stage 2 model alone, so tool-calling clients keep working. Each stage uses a fresh throw-away `agy` conversation, so swarm requests are stateless on the Anygravity side.
- Cost: one swarm request uses one request on each of the two models.

## HTTP API Reference

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/health` | Health check, uptime, goroutine count, and memory stats |
| `GET` | `/metrics` | Prometheus metrics (request count, latency, memory) |
| `GET` | `/v1/models` | List available models (OpenAI format) |
| `GET` | `/v1/models/{id}` | Specific model details |
| `GET` | `/v1/usage` | Antigravity subscription quota (5-hour and weekly buckets) |
| `POST` | `/v1/chat/completions` | OpenAI Chat Completions (streaming and non-streaming) |
| `POST` | `/v1/messages` | Anthropic Messages API (streaming and non-streaming) |
| `POST` | `/messages` | Anthropic Messages API alias |
| `GET` | `/api/tags` | Ollama model tags compatibility |
| `POST` | `/api/show` | Ollama model show compatibility |

---

## Integrated MCP Server

The repository includes an optional standalone MCP server exposing Antigravity subagents and skills directly to Hermes:

```yaml
# Add in ~/.hermes/config.yaml under mcp_servers:
mcp_servers:
  antigravity:
    command: python3
    args: ["/path/to/anygravity/mcp/antigravity_mcp_server.py"]
```

---

## Testing

Run the test suite:

```bash
go test -v ./...
```

---

## License

MIT License. See [LICENSE](LICENSE) for details.
