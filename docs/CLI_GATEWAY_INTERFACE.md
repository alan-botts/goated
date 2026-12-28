# Goated CLI Runtime Interface (Gateway Protocol v1)

Goated supports a language-agnostic **CLI Runtime Interface** (`"gateway": "cli"`). Anyone can write a messaging connector in Go, Python, Rust, Node, Bash, Swift, or Ruby without modifying Goated, so long as the CLI conforms to the subcommands, parameters, JSON schemas, and exit codes below.

## Configuration (`goated.json`)

```json
{
  "gateway": "cli",
  "cli_gateway": {
    "command": ["/path/to/my-cli"],
    "args": ["--state-dir", "/path/to/state"],
    "env": {
      "MY_CLI_OPTION": "value"
    },
    "name": "my-cli",
    "send_timeout_seconds": 30,
    "restart_delay_seconds": 3
  }
}
```

Environment overrides: `GOAT_GATEWAY=cli`, `GOAT_CLI_GATEWAY_COMMAND`, `GOAT_CLI_GATEWAY_NAME`.

## Environment Variables Injected by Goated

Every invocation receives:
- `GOATED_PROTOCOL_VERSION=1`
- `GOATED_GATEWAY_NAME`
- `GOATED_WORKSPACE_DIR`
- `GOATED_LOG_DIR`
- `GOATED_ADMIN_CHAT_ID`
- Any entries from `cli_gateway.env`

## Subcommands

All subcommands are invoked as `<command...> <args...> <subcommand> [flags...]`.

### 1. `info` (Required)

Returns protocol version, name, and supported capabilities. Used at startup and by `./goated doctor`.

- **Exit code:** `0` if healthy; non-zero otherwise.
- **Stdout:** single JSON object:
  ```json
  {
    "protocol_version": 1,
    "name": "my-cli",
    "version": "0.1.0",
    "capabilities": {
      "threads": true,
      "media": true,
      "blocks": false,
      "reactions": false,
      "typing": true,
      "attachments": true
    },
    "formatting": "markdown"
  }
  ```

### 2. `receive` (Required)

Long-running process that streams incoming events as newline-delimited JSON (NDJSON) on stdout. Flush every line immediately. Write diagnostics to stderr.

Supported event `type` values:
- `"ready"` / `"ping"` — keepalive or startup signal.
- `"message"` — single user message (`chat_id`, `text`, optional `message_id`, `thread_id`, `user_id`, `user_name`, `user_username`, `chat_type`, `reply_to_text`, `reply_to_user_name`, `attachments`).
- `"batch"` — multiple messages (`chat_id`, `messages: [...]`).
- `"reaction"` — reaction event (`chat_id`, `reaction`, `reaction_message_id`, `user_id`, `user_name`).

Goated sends `SIGTERM` on shutdown and restarts the process after `restart_delay_seconds` if it exits unexpectedly.

### 3. `send-message` (Required)

```text
<cli> send-message --chat <chat_id> [--thread <thread_id>] [--request-id <id>] --format markdown
```

- **Stdin:** UTF-8 Markdown body.
- **Stdout:** `{"ok": true, "message_id": "..."}` or `{"ok": false, "error": "..."}`.
- **Exit code:** `0` on success, non-zero on failure.

### 4. `send-file` (Optional — when `capabilities.media` is `true`)

```text
<cli> send-file --chat <chat_id> --path <abs_path> [--caption <text>] [--media-type auto|photo|document] [--request-id <id>]
```

- **Stdout:** `{"ok": true, "message_id": "..."}` or `{"ok": false, "error": "..."}`.
- **Exit code:** `0` on success, non-zero on failure.

### 5. `status` (Optional — when `capabilities.typing` is `true`)

```text
<cli> status --chat <chat_id> --state <thinking|idle|error> [--detail <text>]
```

- **Stdout:** `{"ok": true}`.
- **Exit code:** `0` on success.
