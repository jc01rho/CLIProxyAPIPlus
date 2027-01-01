<div align="center">

# CLI Proxy API Plus

**One local endpoint for every AI subscription — a production-hardened fork of [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI), maintained by [jc01rho](https://github.com/jc01rho)**

[![Tag](https://img.shields.io/github/v/tag/jc01rho/CLIProxyAPIPlus?label=release)](https://github.com/jc01rho/CLIProxyAPIPlus/tags)
[![Go Version](https://img.shields.io/github/go-mod/go-version/jc01rho/CLIProxyAPIPlus)](go.mod)
[![License](https://img.shields.io/github/license/jc01rho/CLIProxyAPIPlus)](LICENSE)
[![Upstream](https://img.shields.io/badge/upstream-router--for--me%2FCLIProxyAPI-blue)](https://github.com/router-for-me/CLIProxyAPI)

English | [中文](README_CN.md) | [日本語](README_JA.md) | [한국어](README_KO.md)

**Sponsored by [howtofix.id](https://howtofix.id)**

</div>

## Why this fork

This fork tracks upstream closely and adds fixes learned from running multi-account pools in production:

| Area | What this fork adds |
|---|---|
| **Fallback & cooldown** | HTTP 400 responses trigger model fallback chains (upstream only falls back on 401/403/429/5xx); 429 rate-limit cooldown extends up to 24 hours |
| **Provider quirks** | Strips `interleaved` content blocks for DeepSeek-like providers (DeepSeek.com, nano-gpt.com, deepseek-prefixed models, nanogpt compat); filters empty assistant messages for Mistral; strips `encrypted_content` from xAI reasoning input; enforces a 200-tool cap for xAI; Xiaomi provider prefix matching with reasoning-replay backfill |
| **Management API** | Restores the missing `/v0/management/request-log-success-body` route |
| **Agent-native** | Comprehensive `AGENTS.md` knowledge base for agent-driven workflows |

CLIProxyAPI is a proxy server that provides OpenAI/Gemini/Claude/Codex/Grok compatible API interfaces for CLI tools.

> [!WARNING]
> CLIProxyAPI retired the built-in `/v0/management` endpoints on **January 1, 2027 at 00:00 UTC**. Use [`/v8/management`](docs/management-api-v8.md) for built-in operations. Plugin management and resource paths remain available.
>
> Fork note: this fork keeps its fork-only endpoints under `/v0/management` (routing settings, usage-export, fork provider API keys such as commandcode/deepai/minimax/mistral/opencode/mimocode, fork-only OAuth logins and quotas) because the fork's Management Center calls them there. The retired upstream built-in v0 routes stay retired.

If you want to use CLIProxyAPI on your desktop, we recommend our [EasyCLIProxyAPI](https://github.com/router-for-me/EasyCLIProxyAPI) desktop client. It provides a graphical configuration UI, automatic updates, system tray integration, and one-click start/stop for the CLIProxyAPI service.

You can access the following providers locally and with multiple CLI accounts through any OpenAI (including Responses), Gemini (including Interactions), or Claude-compatible client or SDK.

<table>
<tbody>
    <tr>
        <th align="center" width="100">Provider</th>
        <th align="center">Description</th>
    </tr>
    <tr>
        <td align="center"><a href="https://www.kimi.com/code/?aff=cliproxyapi"><img src="./assets/logo/kimi.svg" alt="Kimi" width="28" height="28" /></a></td>
        <td>Kimi series models (Kimi K3.1 Pro, K3.1 Pro Highspeed, K3, K2.8 Preview, etc.). <a href="https://platform.kimi.ai/docs/guide/kimi-k3-quickstart">Kimi K3</a> is Moonshot AI’s previous-generation flagship and the world’s first open 3T-class model. With 2.8 trillion parameters, native vision, and a 1-million-token context window, K3 is built for long-horizon coding, knowledge work, and reasoning. CLIProxyAPI supports Kimi through OAuth or compatible API interfaces. Try a <strong>Kimi Code plan</strong> (<a href="https://www.kimi.com/code?aff=cliproxyapi">中文站</a> | <a href="https://www.kimi.ai/code?aff=cliproxyapi">Global</a>), or get an <strong>API key</strong> from the Kimi Open Platform (<a href="https://platform.kimi.com?track_id=track-f15622e7182046baa22ca35e006e13a7&aff=cliproxyapi">中文站</a> | <a href="https://platform.kimi.ai?track_id=track-8a28e4b291d84f62af2fccc3e7a21cb3&aff=cliproxyapi">Global</a>). Thanks to Kimi for supporting CLIProxyAPI and the open-source community!</td>
    </tr>
    <tr>
        <td align="center"><a href="https://developers.openai.com/api/docs/models"><img src="./assets/logo/openai.svg" alt="OpenAI" width="28" height="28" /></a></td>
        <td>OpenAI GPT-6 models (GPT-6 Astra, GPT-6.1 Sol, GPT-6.1 Terra, GPT-6 Luna), including access through Codex OAuth. Astra is the flagship for complex reasoning and coding, Sol balances capability and cost, Terra focuses on visual reasoning and computer use, and Luna handles focused, high-volume work.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://www.anthropic.com/claude/fable"><img src="./assets/logo/claude.svg" alt="Anthropic" width="28" height="28" /></a></td>
        <td>Anthropic Claude models (Claude Fable 5.1, Claude Opus 5.5, Claude Sonnet 5.5, Claude Haiku 5.5). Fable 5.1 is built for ambitious, long-running coding and knowledge work; Opus 5.5 brings strong agentic coding at a lower cost.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://antigravity.google/"><img src="./assets/logo/antigravity.svg" alt="Antigravity" width="28" height="28" /></a></td>
        <td>Google Gemini models include Gemini 4 Argon and Gemini 3.8 Flash. CLIProxyAPI supports Gemini API, AI Studio, Vertex AI, Gemini CLI, and Antigravity accounts; model availability varies by channel. Gemini 3.8 Flash is Google's latest Flash model for long-horizon software engineering and agentic workflows. Antigravity's <a href="https://antigravity.google/docs/models/">official model availability</a> lists Claude Sonnet 5.5 (thinking) and Claude Opus 5.5 (thinking) for Google AI Pro (non-trial), Google AI Ultra, and Enterprise.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://docs.x.ai/developers/grok-4-7"><img src="./assets/logo/xai.svg" alt="xAI" width="28" height="28" /></a></td>
        <td>xAI Grok models (Grok 4.7, Grok 4.7 Build Fast, etc.). Grok 4.7 is SpaceXAI's latest model for coding, agentic tasks, and knowledge work.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://dev.meta.ai/docs/overview"><img src="./assets/logo/meta.svg" alt="Meta" width="28" height="28" /></a></td>
        <td>Meta Muse models (Muse Wonder Full, Muse Wonder, Muse Spark 1.3, etc.). CLIProxyAPI supports Muse Code accounts through Meta login and Meta Model API keys, with Muse Spark 1.3 for coding and agentic workflows. Meta has announced Muse Wonder for Meta Model API and Muse Code, and Muse Wonder Full for Muse Code subscribers.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://devin.ai/cli">Devin</a></td>
        <td>Devin models (SWE-2, SWE-2 Flash, GPT-6 Astra, Claude Fable 5.1, etc.). Connect a Devin account with <code>--devin-login</code> to route the models available to that account.</td>
    </tr>
    <tr>
        <td align="center"><a href="https://dev.meta.ai">Meta</a></td>
        <td>Meta Muse Spark series models (Muse Spark 1.3, etc.). Muse Spark is Meta's coding-focused model with a 1M-token context window, native multimodal input (text, image, PDF, video), and reasoning that carries across turns. CLIProxyAPI supports Meta through the OpenAI-compatible Model API at <code>https://api.meta.ai/v1</code>.</td>
    </tr>
</tbody>
</table>



## Overview

- OpenAI/Gemini/Claude/Grok compatible API endpoints for CLI models
- OpenAI Codex support (GPT models) via OAuth login
- Claude Code support via OAuth login
- Grok Build support via OAuth login
- Streaming, non-streaming, and WebSocket responses where supported
- Function calling/tools support
- Multimodal input support (text and images)
- Multiple accounts with round-robin load balancing (Gemini, OpenAI, Claude, Grok)
- Simple CLI authentication flows (Gemini, OpenAI, Claude, Grok)
- Generative Language API Key support
- AI Studio Build multi-account load balancing
- Gemini CLI multi-account load balancing
- Claude Code multi-account load balancing
- OpenAI Codex multi-account load balancing
- Grok Build multi-account load balancing
- OpenAI-compatible upstream providers via config (e.g., OpenRouter)
- Reusable Go SDK for embedding the proxy (see `docs/sdk-usage.md`)

## Supported Providers

This fork includes provider-specific fixes and enhancements for the following backends.

### Standard `openai-compatibility` providers (DeepSeek-like, Mistral, Xiaomi)

The following providers are configured via the standard `openai-compatibility` section in `config.yaml`. No special configuration is needed beyond the standard API key and base URL setup:

- **DeepSeek-like** — Any provider with base URL `api.deepseek.com` / `nano-gpt.com`, or model name starting with `deepseek`. The proxy automatically strips unsupported fields (`interleaved`, `tools[].function.parameters.$schema`, etc.).
- **Mistral** — Set `provider: mistral.ai` in your `openai-compatibility` entry. Empty assistant messages are filtered automatically to prevent 400 errors. `thinking` and `reasoning_effort` fields are stripped as Mistral does not support them.
- **Xiaomi** — Set `provider: xiaomi` (or any name starting with `xiaomi`) in your `openai-compatibility` entry. Reasoning replay is backfilled automatically.

**Example config for DeepSeek:**

    openai-compatibility:
      - name: deepseek
        api-url: https://api.deepseek.com/v1/chat/completions
        api-key: sk-xxxxx
        models:
          - name: deepseek-chat

### xAI (Grok)

xAI uses a **dedicated executor** (`XAIExecutor`), not the `openai-compatibility` path. Configure it via `xai-key` in `config.yaml` or use OAuth login (`xai-login` flag). Supports Grok Responses API, image generation, video creation, and automatic tool normalization (200-tool cap).

**Example config for xAI:**

    xai-key:
      - api-key: xai-xxxxx
        models:
          - name: grok-3
          - name: grok-3-mini


### Meta (Muse Spark)

Meta Model API is OpenAI-compatible (Chat Completions and Responses). Muse Spark has a 1M-token context window and supports text, image, PDF, and video input. Two setup paths are supported:

**Subscription login (recommended).** Log in with your Meta account (`--meta-login`). The device-code flow signs you in against `auth.meta.com`, mints a Model API key from your Muse subscription, and stores it under the `meta` entry in the `openai-compatibility` section of `config.yaml`:

    server --meta-login

**Manual API key.** Get an API key at [dev.meta.ai](https://dev.meta.ai) and configure it via the standard `openai-compatibility` section in `config.yaml`.

**Example config for Meta:**

    openai-compatibility:
      - name: meta
        base-url: https://api.meta.ai/v1
        api-key-entries:
          - api-key: your-meta-model-api-key
        models:
          - name: muse-spark-1.3
            alias: muse-spark-1.3
            max-context-length: 1048576
            input-modalities: [text, image, pdf, video]
            output-modalities: [text]
            thinking:
              levels: ["low", "medium", "high", "xhigh"]


### OpenCode (Zen / Go)

OpenCode has a **dedicated executor** (`OpenCodeExecutor`) instead of the `openai-compatibility` path, because the gateway only serves its free tier to requests that look like they come from the OpenCode client.

**What the gateway checks (measured against the live endpoint):**

- `Authorization: Bearer <key>` — no key (or `public`) means *anonymous*, which is the tier the free models live in.
- `User-Agent` must start with `opencode/` (OpenCode 2.x sends `opencode/<channel>/<version>/<client>`, e.g. `opencode/latest/2.0.27/cli`).
- `x-opencode-session` (or `X-Session-Id` / `x-session-affinity`, which the CLI sets to the same value) must be present; `x-opencode-client` and `x-opencode-project` complete the fingerprint.
- The request body must declare both the `bash` **and** `read` tools, and must carry `"stream": true` — the free tier is served over SSE only, so a buffered request is rejected the same way.
- The session id must match the OpenCode session identifier exactly: `ses_` plus 26 characters of 12 lowercase hex digits followed by 14 base62 characters, where the hex segment is the **bit-inverted** (descending) `millisecond << 12 | counter` value the CLI's `SessionID.create()` produces. UUIDs and ascending ids are rejected even when every other signal is correct. Missing either tool, missing the identity headers, or a non-streaming body returns `403 FreeTierError: OpenCode's free tier can only be used from within OpenCode`.

The executor mirrors the headers on every call and appends minimal `bash`/`read` tool definitions **only** when the client omitted them and the upstream model is a free-tier model (`big-pickle` or any `*-free`); paid models and payloads that already carry both tools are forwarded untouched. For the same free-tier models it asks the gateway to stream and folds the SSE back into a buffered completion, so a non-streaming client request still succeeds.

The `jev-*` models are System One evaluation models, not chat models: the gateway answers `ModelProtocolUnsupported` for them on `/chat/completions`. Call them through `POST /v1/systemone`; the executor forwards that payload to `{base-url}/systemone` (the route OpenCode itself uses) with the configured upstream model name.

`models` is a whitelist and it is required: OpenCode publishes vendor-neutral names (`claude-opus-5`, `gpt-5.5`, ...) that collide with the catalogs of every other provider, so an entry without `models` registers nothing instead of claiming those shared names. Browse the catalog with `GET {base-url}/models` (it answers anonymously) or the model discovery button in the Management Center, then list the models to expose. Point `base-url` at `https://opencode.ai/zen/go/v1` for the Go subscription tier.

`api-key` may be omitted for the free tier — the anonymous `public` credential is filled in automatically.

**Example config for OpenCode:**

    opencode-api-key:
      - api-key: "public"                       # or an oc_sk_ key for paid Zen
        base-url: "https://opencode.ai/zen/v1"  # /zen/go/v1 for OpenCode Go
        prefix: "opencode"
        models:
          - name: "big-pickle"
            alias: "big-pickle"

Management REST: `GET/PUT/PATCH/DELETE /v0/management/opencode-api-key`.

### Mimocode (Xiaomi MiMo)

Mimocode uses Xiaomi's OpenAI-compatible endpoint and sends `X-Mimo-Source: mimocode-cli` by default. Set `headers.X-Mimo-Source` to override that value. An empty `base-url` defaults to `https://api.xiaomimimo.com/v1`; configure separate entries for regional gateways.

`models` is a required exposure whitelist. A credential without explicit models registers no routes, and empty API keys are rejected.

    mimocode-api-key:
      - api-key: "sk-..."
        base-url: "https://api.xiaomimimo.com/v1"
        models:
          - name: "mimo-v2.5-pro"
            alias: "mimo-v2.5-pro"

Management REST: `GET/PUT /v0/management/mimocode-api-key`. OAuth key provisioning starts with `GET /v0/management/mimocode-auth-url`; headless clients can submit the encrypted callback value to `POST /v0/management/mimocode-auth-callback`. For relogin, pass the existing auth file as `?name=...` or its `?auth_index=...` so the persisted `key_name` is reused.

### DeepAI (deepai.org reverse proxy)

DeepAI is not an OpenAI-compatible upstream. The chat surface takes a
`multipart/form-data` body (`chat_style`, `chatHistory`, `model`, `session_uuid`,
`hacker_is_stinky`, `tool_activity_support`, `thinking_image_tool_support`,
`enabled_tools`) and answers with a plain-text stream that carries out-of-band
packets: `\x1C{"tool_activity":"..."}\x1C` activity frames, a
`\x1DTHINKING_START…\x1E<cot>\x1DTHINKING_END` reasoning block, and a trailing
`\x1C{json}` payload (generated images, web results). The executor parses those
into `content`, `reasoning_content` and image markdown, and re-emits them as
OpenAI chat completions.

Anonymous access is the default. The browser mints a single-use `tryit-<digits>-<hex32>`
key per request, where the hex part is `reverse(md5(ua + reverse(md5(ua + reverse(md5(ua + digits + salt)))))`
over the request `User-Agent`; the executor mints the same key when no `api-key`
is configured. Set `api-key` to a dashboard key, plus `headers.Cookie` with a
logged-in session cookie, when a plan-gated model (`genius`) is needed. An
`api-key` of `anonymous` is treated as keyless.

`base-url` defaults to `https://api.deepai.org`. `models` maps client aliases to
one of the three upstream tiers (`standard`, `genius`, `super_genius`); without a
`models` list the built-in catalog is exposed (`deepai-standard`,
`deepai-genius`, `deepai-super-genius`, `gpt-4o-mini`). Upstream reports no token
counts, so usage is estimated from message and answer length.

**Example config for DeepAI:**

    deepai-api-key:
      - api-key: ""                # empty or "anonymous" mints a tryit key per request
        base-url: "https://api.deepai.org"
        models:
          - name: "standard"
            alias: "deepai-standard"
          - name: "super_genius"
            alias: "deepai-super-genius"

Management REST: `GET/PUT/PATCH/DELETE /v0/management/deepai-api-key`.

### MiniMax (MiniMax Code compatible)

MiniMax is sent over its Anthropic Messages endpoint, not the OpenAI-compatible
one, so requests match what the MiniMax Code CLI (`minimax_api` route) sends:
`POST <base-url>/v1/messages` with `x-api-key`, `anthropic-version: 2023-06-01`,
`anthropic-dangerous-direct-browser-access: true`, `User-Agent: MiniMaxCode`,
`X-Mavis-Session-Id` (opaque, derived from the conversation), `X-Mavis-Agent-Id: main`
and `X-Mavis-Timezone-Offset`. Thinking is sent as `adaptive` (with
`output_config.effort` for level-based models) or `disabled`, and custom tools carry
`eager_input_streaming`. Set `headers` to override any default header.

`base-url` defaults to `https://api.minimax.io/anthropic`; use
`https://api.minimaxi.com/anthropic` for the CN region. Without a `models` list the
built-in catalog is exposed (`MiniMax-M4`, `MiniMax-M3`, `MiniMax-M3.1-Flash`). Token
counting is a local estimate.

Management REST: `GET/PUT/PATCH/DELETE /v0/management/minimax-api-key`. `GET` returns
masked keys (`abcd...wxyz`); `PUT`, `PATCH` and `DELETE` accept the masked form and map it
to the stored key, and reject a mask that hides several different keys. A failed save
leaves the running config unchanged. `weight` can be set on a single top-level key (rejected on a grouped entry) or on
each `api-key-entries` item (which also accept `connection-pool`). A masked key that
matches no stored key is rejected on writes. Several models in one
group may share an alias (case-insensitive): the alias is listed once in `/v1/models`, requests
rotate across its members, and the next member is tried when one fails (for example on a quota
error). The same applies to the MiMo and DeepAI key lists.

**Example config for MiniMax:**

    minimax-api-key:
      - api-key: "your-minimax-key"
        base-url: "https://api.minimax.io/anthropic"
        models:
          - name: "MiniMax-M3"
            alias: "minimax-m3"

### Generic usage flow

All providers expose the standard OpenAI-compatible `/v1/chat/completions`, `/v1/chat/completions` (streaming), and `/v1/images/generations` endpoints. Point your client to:

    http://localhost:8317/v1/chat/completions
    Authorization: Bearer <your-api-key>

## Getting Started

CLIProxyAPI Guides: [https://help.router-for.me/](https://help.router-for.me/)

[Claude Code with a Codex backend](examples/claude-code-codex/README.md): optional visible progress, classifier routing, image-tool pass-through, and latency diagnostics.

## Management API

See the [v8 Management API reference](docs/management-api-v8.md).

## Usage Statistics

Since v6.10.0, CLIProxyAPI and [CPAMC](https://github.com/router-for-me/Cli-Proxy-API-Management-Center) no longer ship built-in usage statistics. If you need usage statistics, use:

- [Keeper usage export operator runbook](docs/keeper-export.md)

### [CPA Usage Keeper](https://github.com/jc01rho/cpa-usage-keeper) (recommended)

> **Track usage with this.** This fork's companion dashboard for CLIProxyAPIPlus: standalone persistence and visualization service with periodic data sync, SQLite storage, aggregate APIs, and a built-in dashboard for usage and statistics. It additionally supports multiple CPA instances in one Keeper and a bearer-credential push protocol (`/api/v1/export/*`, see the [Keeper export runbook](docs/keeper-export.md)).

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/jc01rho/cpa-usage-keeper/main/assets/screenshots/overview-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="https://raw.githubusercontent.com/jc01rho/cpa-usage-keeper/main/assets/screenshots/overview-light.png" />
    <img src="https://raw.githubusercontent.com/jc01rho/cpa-usage-keeper/main/assets/screenshots/overview-light.png" alt="CPA Usage Keeper overview dashboard" width="720" />
  </picture>
</p>

### [CPA-Manager-Plus](https://github.com/seakee/CPA-Manager-Plus)

Full CLIProxyAPI management center with request-level monitoring and cost estimates. CPA-Manager tracks collected requests by account, model, channel, latency, status, and token usage; estimates cost with editable model prices and one-click LiteLLM price sync; persists events in SQLite; and provides Codex account-pool operations with batch inspection, quota detection, unhealthy account discovery, cleanup suggestions, and one-click execution for day-to-day multi-account maintenance.

### [Oh-My-CPA](https://github.com/WizisCool/oh-my-cpa)

Web console for CLIProxyAPI v8+, built on `shadcn/ui` with a modern UI/UX, fluid motion, and desktop and mobile layouts. Centralizes providers, OAuth, visual routing, and built-in plugins, with comprehensive request records (latency, TTFT, tokens, diagnostics, and model substitutions), live routing, multi-dimensional pricing analytics, quota window warmup and forecasting, and Agent/MCP tools. Protected by AES-GCM encryption and automatic config backups, supporting direct binary runs, Docker deployment, and one-click OMC/CPA updates.

## SDK Docs

- Usage: [docs/sdk-usage.md](docs/sdk-usage.md)
- Advanced (executors & translators): [docs/sdk-advanced.md](docs/sdk-advanced.md)
- Access: [docs/sdk-access.md](docs/sdk-access.md)
- Watcher: [docs/sdk-watcher.md](docs/sdk-watcher.md)
- Custom Provider Example: `examples/custom-provider`

## Integrations

- **GitLab Duo provider**: [docs/gitlab-duo.md](docs/gitlab-duo.md) — use GitLab Duo as a first-class provider
- **Kiro login methods**: [docs/kiro-login.md](docs/kiro-login.md) — Builder ID, social, IAM Identity Center (organization) and `ksk_` API keys, plus the kiro-cli import path

## Contributing

Contributions are welcome! Please feel free to submit a Pull Request.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## Who is with us?

Those projects are based on CLIProxyAPI:

### [omo-cpa](https://github.com/jc01rho/omo-cpa)

omo(senpi) plugin for this proxy. It registers the live model catalog as the primary provider `cliproxyapi` and the last-resort provider `cliproxyapi-last`, and reports health, account usage, and fallback chains.

### [vibeproxy](https://github.com/automazeio/vibeproxy)

Native macOS menu bar app to use your Claude Code & ChatGPT subscriptions with AI coding tools - no API keys needed

### [Subtitle Translator](https://github.com/VjayC/SRT-Subtitle-Translator-Validator)

A cross-platform desktop and web app to translate and validate SRT subtitles using your existing LLM subscriptions (Gemini, ChatGPT, Claude, etc.) via CLIProxyAPI - no API keys needed.

### [CCS (Claude Code Switch)](https://github.com/kaitranntt/ccs)

CLI wrapper for instant switching between multiple Claude accounts and alternative models (Gemini, Codex, Antigravity) via CLIProxyAPI OAuth - no API keys needed

### [Quotio](https://github.com/nguyenphutrong/quotio)

Native macOS menu bar app that unifies Claude, Gemini, OpenAI, and Antigravity subscriptions with real-time quota tracking and smart auto-failover for AI coding tools like Claude Code, OpenCode, and Droid - no API keys needed.

### [ProxyPilot](https://github.com/Finesssee/ProxyPilot)

Windows-native CLIProxyAPI fork with TUI, system tray, and multi-provider OAuth for AI coding tools - no API keys needed.

### [CPA-XXX Panel](https://github.com/ferretgeek/CPA-X)

A lightweight web admin panel for CLIProxyAPI with health checks, resource monitoring, real-time logs, auto-update, request statistics and pricing display. Supports one-click installation and systemd service.

### [CLIProxyAPI Tray](https://github.com/kitephp/CLIProxyAPI_Tray)

A Windows tray application implemented using PowerShell scripts, without relying on any third-party libraries. The main features include: automatic creation of shortcuts, silent running, password management, channel switching (Main / Plus), and automatic downloading and updating.

### [霖君](https://github.com/wangdabaoqq/LinJun)

霖君 is a cross-platform desktop application for managing AI programming assistants, supporting macOS, Windows, and Linux systems. Unified management of Claude Code, Gemini CLI, OpenAI Codex, and other AI coding tools, with local proxy for multi-account quota tracking and one-click configuration.

### [CLIProxyAPI Dashboard](https://github.com/itsmylife44/cliproxyapi-dashboard)

A modern web-based management dashboard for CLIProxyAPI built with Next.js, React, and PostgreSQL. Features real-time log streaming, structured configuration editing, API key management, OAuth provider integration for Claude/Gemini/Codex, usage analytics, container management, and config sync with OpenCode via companion plugin - no manual YAML editing needed.

### [All API Hub](https://github.com/qixing-jk/all-api-hub)

Browser extension for one-stop management of New API-compatible relay site accounts, featuring balance and usage dashboards, auto check-in, one-click key export to common apps, in-page API availability testing, and channel/model sync and redirection. It integrates with CLIProxyAPI through the Management API for one-click provider import and config sync.

### [Shadow AI](https://github.com/HEUDavid/shadow-ai)

Shadow AI is an AI assistant tool designed specifically for restricted environments. It provides a stealthy operation
mode without windows or traces, and enables cross-device AI Q&A interaction and control via the local area network (
LAN). Essentially, it is an automated collaboration layer of "screen/audio capture + AI inference + low-friction delivery",
helping users to immersively use AI assistants across applications on controlled devices or in restricted environments.

### [ProxyPal](https://github.com/buddingnewinsights/proxypal)

Cross-platform desktop app (macOS, Windows, Linux) wrapping CLIProxyAPI with a native GUI. Connects Claude, ChatGPT, Gemini, GitHub Copilot, and custom OpenAI-compatible endpoints with usage analytics, request monitoring, and auto-configuration for popular coding tools - no API keys needed.

### [CLIProxyAPI Quota Inspector](https://github.com/AllenReder/CLIProxyAPI-Quota-Inspector)

Ready-to-use cross-platform quota inspector for CLIProxyAPI, supporting per-account codex 5h/7d quota windows, plan-based sorting, status coloring, and multi-account summary analytics.

### [CLIProxy Pool Watch](https://github.com/murasame612/CLIProxyPoolWidget)

Native macOS SwiftUI app for monitoring ChatGPT/Codex account quotas in CLIProxyAPI pools. Displays account availability, Plus-base capacity, 5-hour and weekly quota bars, plan weights, and restore forecasts through the Management API.

### [Panopticon](https://github.com/eltmon/panopticon-cli)

Multi-agent orchestration for AI coding assistants. Runs CLIProxyAPI as a local sidecar so its agents can drive GPT models through a ChatGPT subscription, pointing Claude Code at an Anthropic-compatible endpoint with no OpenAI API key required.

### [Tunnel Agent](https://github.com/Villoh/tunnel-agent)

Windows desktop UI that manages CLIProxyAPI and Perplexity WebUI Scraper from a single interface, inspired by Quotio and VibeProxy. Connect OAuth providers (Claude, Gemini CLI, Codex, Kimi, Antigravity), custom API keys, and Perplexity session accounts, then point any coding agent at the local endpoint.

> [!NOTE]
> The projects listed above integrate with upstream CLIProxyAPI. Compatibility with this fork is not guaranteed for all features.

### [Quotio Desktop](https://github.com/xiaocoss/quotio-desktop)

Cross-platform (Tauri) port of Quotio for Windows, macOS and Linux. Manages a pool of AI accounts (Codex, Claude Code, GitHub Copilot, Gemini CLI, Antigravity, Kiro, Cursor, Trae, GLM) through CLIProxyAPI, with per-account 5-hour/weekly quota bars, Codex rate-limit reset credits with one-click reset, smart scheduling, usage statistics, and multi-instance Codex — no API keys needed.

### [Universal Chat Provider](https://github.com/maxdewald/vscode-universal-chat-provider)

VS Code extension that brings your Claude, ChatGPT/Codex, Antigravity, Grok, and Kimi subscriptions into GitHub Copilot Chat as native language models — and can power your Git commit messages, chat titles, and summaries too. Runs CLIProxyAPI in a fully managed background lifecycle (download, verify, supervise) shared across all windows, so it's zero-setup. No API keys needed, just OAuth.

### [CPA-Tray-Powershell](https://github.com/ztzpro/CPA-Tray-Powershell.git)

A PowerShell-based Windows system tray launcher for CLIProxyAPI. It supports running in the background without a console window, opening the management page, keeping the backend running after the management window closes, and reopening the page from the tray. It also supports checking for CLIProxyAPI updates on startup, SHA-256 verification with rollback, one-click CLIProxyAPI restart and update, PID-validated process management, and safe service shutdown.

### [Grok Search MCP](https://github.com/MapleMapleCat/Grok_Search_Mcp)

An HTTP-only Model Context Protocol server that uses a CLIProxyAPI deployment to provide Grok-powered real-time web search, X/Twitter search, and model discovery to MCP clients. It adds MCP transport, client API-key management, quotas, usage tracking, and a web administration panel.

### [AIUsage](https://github.com/sylearn/AIUsage)

Native macOS SwiftUI dashboard for AI subscriptions and coding proxies. It manages official CLIProxyAPI releases end to end (download, verify, supervise, update, and roll back), unifies OAuth accounts and live models, and connects one gateway to Codex, Claude Code/Science, OpenCode, or OpenAI/Anthropic/Gemini clients, with optional LAN access.


### [WebBrain](https://github.com/webbrain-one/webbrain)

Browser agent that can connect to CLIProxyAPI's local OpenAI-compatible endpoint as a model provider. See WebBrain's independent [setup, security, and account-risk guide](https://webbrain.one/docs/easy-cli-proxy/) for using CLIProxyAPI through EasyCLIProxyAPI.

### [Infinitus](https://github.com/deathemperor/infinitus)

Native macOS menu bar app that runs a fleet of Claude accounts through CLIProxyAPI's Management API (claude-swap and 9Router too): 5h / 7d / per-model quota gauges, switch / hold / star from the popup, a run-rate forecast of when each window runs out, and an iPhone companion that mirrors it all - no API keys needed.

### [PiCloud](https://github.com/cookerpapa/pi-cloud)

Self-hosted coding-agent platform built on the Pi SDK, with a web UI, concurrent subagents, and CubeSandbox KVM workspaces. Uses CLIProxyAPI as its provider gateway, keeping provider credentials outside the guest workspaces.

### [cc-status-line](https://github.com/kinka/cc-status-line)

Claude Code status line for CLIProxyAPI: per-account Codex / Grok / Antigravity / Claude quotas (5h / 7d / weekly) and reset countdown for the current instance. Picks the CPA instance from `ANTHROPIC_BASE_URL` and reads quotas through the Management API.

### [CLIProxy Quota Tray](https://github.com/ZYHUO/CLIProxy-Quota-Tray)

Cross-platform Electron tray dashboard for CLIProxyAPI. Shows the real OAuth quota windows per account across ChatGPT/Codex, Claude, Gemini/Antigravity, Grok, Kimi and Cursor, estimates usage-queue cost, and tracks OpenAI/Claude service status. Dark terminal-style UI; runs on Windows and Linux.

### [panel4cliproxyapi](https://github.com/yaanlaan/panel4cliproxyapi)

A modern, responsive web dashboard and management console for CLIProxyAPI built with React and Tailwind CSS. Features multi-provider OAuth login with LAN redirect assistance, visual zero-YAML configuration, real-time traffic analytics charts, client API key management, core version checking & hot-reloading, and a live SSE streaming playground.

### [sub2api](https://github.com/PlaygrndLabs/sub2api)

A Cloudflare-based LLM gateway and proxy server: CLIProxyAPI deployed to Cloudflare Workers + Containers in one click. Logins and config persist in R2, the dashboard sits behind a password, and API calls are refused until a client API key exists.

### [Hermes CLIProxyAPI Provider](https://github.com/duu261/hermes-cliproxyapi-provider)

Model-provider plugin for [Hermes Agent](https://github.com/NousResearch/hermes-agent) that registers one Hermes provider per CLIProxyAPI provider, each on the wire its executor accepts (Anthropic Messages, Responses or Chat Completions), with context windows and reasoning levels read from CLIProxyAPI. Optional read-only Management API pass for exact provider grouping. A companion plugin adds a `/cpa` chat command for each pool's account health and, on request, each account's live quota. Listed in the [Hermes plugin catalog](https://hermes-agent.nousresearch.com/docs/plugins): `hermes plugins install cliproxyapi-provider` and `hermes plugins install cpa-status`.

### [Ebb](https://github.com/lucasnsaraujo/ebb)

Native macOS menu bar app for CLIProxyAPI pools. It shows how much of the pool's Claude, Codex and other providers' 5-hour and weekly limits is left and when it comes back, and sets each login's routing weight through the Management API so the accounts drain evenly.

### [Nia Live Demo](https://github.com/nia-teams/nia-live-demo)

Real-time full-duplex voice companion with a live, interactive SVG/HTML canvas. It combines two CLIProxyAPI capabilities: the Codex GPT-Live 1.1 media relay (`gpt-live-1-codex`, WebRTC + Sideband) for voice with instant barge-in, and `ultrafast` Responses (`gpt-6.1-sol` / `gpt-6-astra`) for drawing and editing the canvas while you talk.

### [Hyphantria](https://hyphantria.com)

Native macOS schematic and PCB design app with AI-assisted component creation, reference-design adoption, and joint placement and routing optimisation. Natively supports CLIProxyAPI for connecting its AI-assisted features to your AI providers.

### [opencode-models-discovery](https://github.com/yuhp/opencode-models-discovery)

[OpenCode](https://opencode.ai) plugin (`opencode-models-discovery`) that auto-discovers models from CLIProxyAPI's `/v1/models` endpoint and injects them at runtime without maintaining static `models` or `variants` blocks in `opencode.json`. Built-in `modelInfoFormat: "cliproxyapi"` combines `models.dev` capabilities with CLIProxyAPI's `/v1/models?client_version=...` catalog to overlay context/output limits and `supported_reasoning_levels` variants.

### [CPA Deck](https://github.com/ZenithSeraph/cpa-deck)

A lightweight, all-in-one Linux console built on CLIProxyAPI's native APIs. Run a personal pool, share one with friends, or manage separate pools for small teams and research groups. Start from scratch or connect existing instances on the same host. Assign admins per pool, add Codex accounts via OAuth and issue API keys. Deck integrates with Key Billing and Usage Keeper for per-key limits, usage reports and account quotas. Managed mode supports scheduled maintenance and can automatically pause and resume Codex accounts based on quota. Model requests stay on your existing gateway.

> [!NOTE]  
> If you developed a project based on CLIProxyAPI, please open a PR to add it to this list.

## More choices

Those projects are ports of CLIProxyAPI or inspired by it:

### [9Router](https://github.com/decolua/9router)

A Next.js implementation inspired by CLIProxyAPI, easy to install and use, built from scratch with format translation (OpenAI/Claude/Gemini/Ollama), combo system with auto-fallback, multi-account management with exponential backoff, a Next.js web dashboard, and support for CLI tools (Cursor, Claude Code, Cline, RooCode) - no API keys needed.

### [OmniRoute](https://github.com/diegosouzapw/OmniRoute)

Never stop coding. Smart routing to FREE & low-cost AI models with automatic fallback.

OmniRoute is an AI gateway for multi-provider LLMs: an OpenAI-compatible endpoint with smart routing, load balancing, retries, and fallbacks. Add policies, rate limits, caching, and observability for reliable, cost-aware inference.

### [Codex Switch](https://github.com/9ycrooked/CodexSwitch)

This is a tool built with Tauri 2 + Vue 3 for managing multiple OpenAI Codex desktop accounts. Switch between saved ChatGPT/Codex certification profiles, check 5-hour and weekly quota usage in real time, verify token health, view active account details, and import or save auth.json files without manual copying.

### [cliproxy-rs](https://github.com/vayungodara/cliproxy-rs)

A Rust port of CLIProxyAPI that reads the same `config.yaml` and auth files and serves the same routes and v8 Management API, so you can switch between the two in either direction. Ships as a single binary with the management dashboard built in (per-account 5-hour and weekly quota view, account sign-in, client setup guides), and adds an opt-in `soonest-reset` routing strategy that spends the account whose weekly window resets first.

> [!NOTE]  
> If you have developed a port of CLIProxyAPI or a project inspired by it, please open a PR to add it to this list.

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.
