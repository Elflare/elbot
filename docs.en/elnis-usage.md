<!-- This file is auto-translated from docs/elnis-usage.md. Do not edit manually. -->

# Elnis Configuration and Usage

This article follows [Elnis listening hub](elnis.md) and explains how to enable Elnis, configure Elwisp policies, and use Elvena to deliver events.

## Quick Start

```toml
enabled = true # Elnis master switch; HTTP runtime will not start if false.
allowed_tools = ["web_search", "web_extract"] # Default allowed ElBot internal tools preloaded by Elwisp.

[http]
addr = "127.0.0.1:32170" # Recommended to bind to local address first; use a reverse proxy or intranet forwarding when exposure is needed.
max_body_bytes = 1048576 # Maximum body size for a single Elvena request.
queue_size = 128 # Background queue length for llm mode.
workers = 2 # Number of background workers for llm mode.
read_header_timeout_seconds = 5 # Request header read timeout.
read_timeout_seconds = 30 # Read timeout for the entire request (including body).
write_timeout_seconds = 300 # Timeout for handler execution and response writing; direct mode may involve external I/O, so the default is more lenient.
idle_timeout_seconds = 60 # Keep-alive idle connection timeout.

[tokens.home]
token_env = ["ELNIS_HOME_TOKEN"] # Read from system environment variables or .env in the config directory.

[delivery_disabled]
targets = [
  # { platform = "telegram" }, # Disable all deliveries for the entire telegram platform.
  # { platform = "telegram", type = "private", id = "123456789" },
  # { platform = "qqonebot", type = "group", id = "987654321" },
]

# Elwisp is enabled by default; configure only when you need to restrict tokens, override delivery strategies, or disable it.
[elwisps.server-watchdog]
allowed_tokens = ["home"]
allowed_tools = ["shell", "web_search"] # Overrides top-level allowed_tools if present.
disabled_external_tools = ["danger_tool"] # External tools are allowed by default; only specified tools are disabled here.
disabled_targets = [
  # { platform = "qqonebot", type = "group", id = "987654321" },
]

[elwisps.spike-checker]
enabled = false # This Elwisp is disabled only if explicitly set to enabled=false.
```

`.env` example:

```dotenv
ELNIS_HOME_TOKEN=change-me
```

Configuration Notes:

- **Startup Condition**: Elnis HTTP runtime will not start if `enabled=false`.
- `elbot client` is a CLI-only mode; Elnis HTTP runtime will not start even if `enabled=true`. Use `elbot run` or `elbot service run` when you need to receive events.
- `targets=[{"platform":"cli"}]` only takes effect in two cases: Elnis and the CLI are in the same `elbot run` foreground process, or the service mode has enabled the CLI remote server. Independent `elbot client` processes must connect to the server before they can receive notifications.
- **token**: Do not write the token directly into the configuration; place it in system environment variables or the `.env` file in the config directory. `token_env` supports multiple variable names to be tried in order; `allowed_tokens` restricts which tokens can deliver on behalf of the Elwisp; if omitted, any authenticated token is allowed.
- **Elwisp Activation**: Enabled by default. An Elwisp will receive events if `[elwisps.<name>]` is not specified, if it is specified but `enabled` is omitted, or if `enabled=true`. It is disabled only if explicitly set to `enabled=false`.
- **Tool Whitelist**: The top-level `allowed_tools` is the default whitelist for ElBot internal tools; it is overridden if a specific Elwisp has its own `allowed_tools`. External tools are allowed by default, and specific items can be disabled using `disabled_external_tools` for an individual Elwisp.
- **Delivery**: Allowed by default; only targets explicitly listed in `[delivery_disabled].targets` or a specific Elwisp's `disabled_targets` will be prohibited.
- **Timeout**: Values less than or equal to 0 will use the security default values mentioned above; 0 cannot be used to disable timeouts.
- **Exposure**: Non-loopback addresses should be placed behind a reverse proxy, which should handle TLS, connection limits, and request rate limiting; application-layer timeouts cannot replace these boundaries.

When you need ElBot to generate an Elwisp, simply state your requirements in a superadmin Session in work mode, for example: `@tool:elwisp_creator Help me create an Elwisp that monitors RSS updates and delivers summaries via Elnis`.

After starting, you can use curl to test a `direct` event:

```bash
curl -sS http://127.0.0.1:32170/elvena/v3/events \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer change-me' \
  -d '{
    "version":"elvena.v3",
    "elwisp":{"name":"server-watchdog"},
    "source":"minecraft-main",
    "id":"cpu-alert-001",
    "mode":"direct",
    "title":"Server CPU Anomaly",
    "content":"minecraft-main CPU usage exceeded the threshold.",
    "targets":[{"platform":"cli"}]
  }'
```

Sending the same `elwisp.name + source + id` again will return a duplicate response and will not be redistributed.

## Elvena Request Example

```json
{
  "version": "elvena.v3",
  "elwisp": {
    "name": "server-watchdog",
    "tags": ["server", "prod"]
  },
  "source": "minecraft-main",
  "id": "cpu-alert-001",
  "mode": "llm",
  "title": "服务器 CPU 异常",
  "format": "elyph",
  "content": "#task investigate_cpu_alert - 检查服务器 CPU 异常并判断是否需要通知",
  "model_slot": "elwisp2",
  "tool_list_names": ["shell"],
  "tools": [
    {
      "name": "server_status",
      "description": "查询 minecraft-main 当前服务状态和最近错误摘要",
      "schema": {
        "type": "object",
        "properties": {
          "detail": {"type": "boolean"}
        }
      },
      "timeout_seconds": 10,
      "endpoint": "http://127.0.0.1:32171/tools/server_status"
    }
  ],
  "targets": [
    {"platform": "cli"},
    {"platform": "telegram", "type": "private", "id": "123456789"}
  ],
  "meta": {
    "severity": "warning",
    "host": "mc-main-01"
  }
}
```

### direct calls-only example

Withdraw a message via the QQ OneBot native interface `delete_msg`, where `params.message_id` is the platform message ID. This event only executes the API and does not send additional messages.

```json
{
  "version": "elvena.v3",
  "elwisp": {"name": "hook-recall"},
  "source": "rules-hook",
  "id": "recall-qqonebot-1024",
  "mode": "direct",
  "targets": [{"platform": "qqonebot", "type": "group", "id": "987654321"}],
  "calls": [
    {
      "platform": "qqonebot",
      "api": "delete_msg",
      "params": {"message_id": 1024}
    }
  ]
}
```

## Segments (Multimodal Message Segments)

`segments` is used to send images and files, while `content` is retained as a plain text fallback. In `direct/record` requests, at least one of `content`, `segments`, or `calls` must be provided; `llm` mode still requires `content` to be provided.

Behavior remains unchanged when `segments` is empty; when non-empty, rendering prioritizes `segments`, with `content` serving as additional text.

| Field | Type | Required | Description |
| --- | ---: | :---: | --- |
| `kind` | string | Yes | `text`, `image`, `file`. |
| `text` | string | Required for text | Plain text content, not persisted to disk. |
| `url` | string | Either `url` or `media` for image/file | `http://`, `https://`, or `data:` base64 URI. |
| `media` | string | Either `url` or `media` for image/file | Full `media:<64-bit lowercase SHA-256>` of existing media. Media content will not be returned to external Elwisp. |
| `name` | string | No | Filename, used for downloading, saving, and display. |
| `mime_type` | string | No | MIME type hint. |

Download and Storage:

- **Download on demand**: `record`, rejected, duplicate, or queued-only events do not download source media; references will be established for existing media IDs in queued tasks.
- **direct**: When there is an actual delivery target, media is imported into or reused from the Media Center, and no download copy is kept in the Elnis sandbox; image/file output is also supported, automatically falling back to text descriptions if the platform does not support them.
- **llm**: Inputs are materialized into stable media IDs during actual execution; the Session saves the ID, which is then resolved before the request is sent.
- **workspace**: Ordinary work files continue to be managed by the sandbox; report attachments are imported into the center once it is determined that persistent delivery is required.
- **Filename**: The original name is preserved if an extension (including `.PNG`) already exists; it is only completed when no extension is present.
- **Restrictions**: File size is limited by `[segment].max_file_bytes` in `elnis.toml` (default 100MB); `data:` URIs only support base64 encoding and are similarly limited after decoding; local protocols such as `file://` are prohibited.

### Example

```json
{
  "version": "elvena.v3",
  "elwisp": {"name": "monitor"},
  "source": "prod-server",
  "id": "cpu-chart-002",
  "mode": "direct",
  "title": "CPU Anomaly",
  "content": "CPU spiked to 90%",
  "segments": [
    {"kind": "text",  "text": "Server CPU spiked to 90%, see attached image for details."},
    {"kind": "image", "url": "https://monitor.example.com/chart.png", "name": "cpu_chart.png"},
    {"kind": "file",  "url": "https://logs.example.com/dump.txt", "name": "cpu_dump.txt"}
  ],
  "targets": [{"platform": "cli"}]
}
```

When reusing images from the Media Center, you can use `{"kind":"image","media":"media:<sha256>"}`, replacing `<sha256>` with the hash from the actual media ID; the `url` is no longer required.

### report_segments in LLM Results

After the background LLM processes an event, the `report_segments` of the `JSONResult` can include images / files:

- Choose one of `path`, `url`, or `media`: use `path` for local attachments, providing a relative path within the current task working directory; absolute paths, `~`, `..`, or symlinks/junctions that escape the directory are not allowed. Use `url` for remote attachments, providing an absolute HTTP(S) URL. Use `media` for existing media, providing the full `media:<sha256>`.
- The host imports attachments when preparing the report, and the outbox saves stable media IDs; therefore, retries are still possible even after the original workspace files are deleted.

```json
{
  "completed": true,
  "need_report": true,
  "report": "Analysis complete, see screenshot.",
  "report_segments": [
    {"type": "image", "path": "chart.png"}
  ]
}
```

### Output Association and Cleanup

Media references are divided into four levels and are released in the following order:

1. **Sending / outbox pending retry**: Keep valid references.
2. **After successful sending**: Associated with the corresponding platform message for subsequent reference replies (speculative associations are not created when the correspondence cannot be determined).
3. **Sent cache**: The retention period reuses `app.toml`'s `[maintenance.sandbox_cleanup].retention_days`; it is not retained if the value is not positive; Cache expiration only releases associated references; independent references for Sessions, Transcripts, forks, and reports pending retry are still retained.
4. **Orphan Cleanup**: After all references disappear and a 1-hour grace period passes, the media maintenance task cleans up the entity and its record; if deletion fails, the state is preserved for retry.

The start of the grace period is stored in the database; time spent with ElBot shut down is also counted, and it is not reset upon restart; After the grace period expires, cleanup occurs during the **next** execution of the maintenance task, rather than being deleted immediately at the exact one-hour mark. This task reuses the sandbox cleanup schedule, but does not delete Media Center content based on the age of directory files.

QQ OneBot, QQ Official, and Telegram support restoring associated media in quoted replies: replying to the last assistant message of one's own Session will restore that Session, while replying to an earlier message will Fork from that position. Elwisp remote tools only operate on their own files and do not obtain host media export paths, RPC, or storage credentials.

## Fields and Responses

| Field | Required | Description |
| --- | ---: | --- |
| `version` | Yes | Protocol version, currently `elvena.v3`. |
| `elwisp.name` | Yes | Elwisp name, also one of the source identities; only English letters, numbers, `_`, and `-` are allowed; dots are not permitted. |
| `elwisp.tags` | No | Elwisp tags, used for logs and statistics. |
| `source` | Yes | Specific event source, such as service name, script name, or RSS name. |
| `id` | Yes | Unique event ID within the source. |
| `created_at` | No | Timestamp of the external event; if missing, the reception time is used. |
| `mode` | Yes | `record`, `direct`, or `llm`. |
| `title` | No | Event title, used for notifications and background Session titles. |
| `format` | No | `text` or `elyph`, defaults to `text`. |
| `content` | No | Event body. Required in `llm` mode, where ELyph `#task` is recommended; can be empty in `direct`/`record` modes, but at least one of `content`, `segments`, or `calls` must be provided. |
| `model_slot` | No | Only `elwisp1`, `elwisp2`, or `elwisp3`; falls back to `work` if left blank or if the corresponding slot is not configured. |
| `tool_list_names` | No | Internal tool or Skill names preloaded for background tasks; ordinary tools inject the schema, while Skills inject descriptions and automatically inject the runner; must be within the Elnis `allowed_tools` range; `discover_tool` is ignored. |
| `tools` | No | External tools declared by Elwisp along with the event; allowed by default, rejected if they match the `disabled_external_tools` of that Elwisp. |
| `targets` | Yes | Array of desired delivery targets, see [Delivery Targets](#投递目标与安全边界) for semantics; final decision is made by Elnis. |
| `calls` | No | Array of platform-native API calls. Each item contains `platform`, `api`, and `params`; if `platform` is omitted, the platform of the first resolved target is used. For `direct` requests, if only `calls` are present without `content`/`segments`, only the API is executed and no message is sent. |
| `meta` | No | Original supplementary data, used only for records and prompt appending. |

The HTTP response only indicates whether Elnis has accepted or rejected the request, without waiting for the LLM to complete:

```json
{
  "accepted": true,
  "duplicate": false,
  "event_key": "server-watchdog/minecraft-main/cpu-alert-001",
  "mode": "llm",
  "status": "queued"
}
```

Each request body must contain exactly one JSON value; trailing whitespace is allowed. A second JSON value or invalid content will return `400`. Business rejections return `400`, authentication rejections return `401`, and internal or IO failures during reception return `500`. Unknown fields are ignored and do not participate in protocol semantics, normalization, event `content_hash`, or auditing; fields requiring formal semantics should be added to the corresponding protocol version.

If a platform transmission returns an error after partial success, the failure receipt is not used to associate messages or recover delivery; reporting a retry may duplicate fragments that have already been delivered. Other deliveries that have been separately confirmed as successful and persisted will still be skipped.

## Delivery Targets and Security Boundaries

`targets` must be an array; Elwisp can only declare the desired targets, and the final decision is made by Elnis:

- Only specify `platform`: deliver to the superadmin of that platform.
- `type=private` / `type=group` + `id`: deliver to a specified private chat / group chat on the platform.
- `platform=all`: deliver to the superadmins of all enabled platforms; `type` or `id` cannot be specified simultaneously.

Elnis allows delivery by default; it is only prohibited when matching `[delivery_disabled].targets` or a single Elwisp's `disabled_targets`. `{ platform = "telegram" }` in the disable configuration indicates that all deliveries to that platform are disabled.

Security Conventions:

- Token names are used only for logs and audits and are not equivalent to the Elwisp identity; the raw token is not written to logs.
- `model_slot` can only be selected from `elwisp1/2/3` and cannot specify any arbitrary internal mode name.
- Elwisp cannot bypass the Tool Runtime and Security Policy to call internal tools; names in `tool_list_names` will all be adjudicated by `allowed_tools`.
- External `tools` are allowed by default and are injected via ToolRun as model-callable function names in the form of `elwisp_<elwisp>_<tool>`; a single Elwisp can disable them using `disabled_external_tools`.
- External tool calls are initiated by Elnis as HTTP JSON POST requests to the declared endpoint; the external tool itself is responsible for the actual risk boundary, and Elnis treats them as low-risk.
