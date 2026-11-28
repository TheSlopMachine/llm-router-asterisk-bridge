# llm-router-asterisk-bridge

Serves Claude Code sessions to the llm-router subscription plugin. It runs Claude Code, the official CLI by Anthropic, signed in with your own Claude subscription.

The plugin starts this image in a container and sends OpenAI-shaped chat requests to it. You never run it by hand.

## How it works

- **Claude Code is not in the image.** At first start the bridge downloads the pinned official build from `downloads.claude.ai` and checks it against the release manifest.
- **Sign-in happens in Claude Code.** The bridge runs `claude auth login` in a terminal. You open the sign-in page on claude.ai and paste the code into the dashboard form, which types it into Claude Code. The sign-in stays in the account's Claude Code directory. The bridge never reads it.
- **No built-in tools.** Every session starts with `--tools ""`, `--restricted`, `--strict-mcp-config` and `--disable-slash-commands`. A session that offers any other tool ends at once.
- **Client tools arrive over MCP.** Each conversation gets a loopback MCP server with the client's tools. A tool call waits until the client sends the tool result in its next request.
- **Conversations stay alive.** The next request of a conversation goes to the running process. A finished reply is also recorded, so a later request resumes it in a fork with `--resume-session-at`.

Use it only with your own subscription, for yourself. Do not give other people access to it.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `ASTERISK_TOKEN` | required | Bearer token of the API, at least 32 characters. |
| `ASTERISK_CLAUDE_VERSION` | required | Claude Code version to install, `MAJOR.MINOR.PATCH`. |
| `ASTERISK_DATA_DIR` | `/data` | Binaries, accounts, sessions and the session index. |
| `ASTERISK_LISTEN` | `:8080` | API address. |
| `ASTERISK_RELAY_PORT` | `8081` | Loopback port of the MCP relay. |
| `ASTERISK_MAX_LIVE_PER_ACCOUNT` | `4` | Live Claude Code processes per account. |
| `ASTERISK_IDLE_SECONDS` | `1800` | Idle time before a live process closes. |
| `ASTERISK_TOOL_WAIT_SECONDS` | `1800` | Time a tool call waits for the client's result. |
| `ASTERISK_SESSION_DAYS` | `7` | Age at which session transcripts are deleted. |
| `ASTERISK_DOWNLOAD_URL` | `https://downloads.claude.ai/claude-code-releases` | Claude Code release server. |

## API

Every route needs `Authorization: Bearer <ASTERISK_TOKEN>`.

| Route | Purpose |
|---|---|
| `GET /health` | Install state and live processes per account. |
| `GET /accounts/{slot}` | Sign-in status of an account. |
| `GET /accounts/{slot}/models` | Models Claude Code offers the account, with their effort levels. |
| `POST /accounts/{slot}/login` | Start a sign-in. Returns the URL to open. |
| `POST /accounts/{slot}/login/code` | Send the code from the sign-in page: `{"code": "..."}`. |
| `DELETE /accounts/{slot}/login` | Cancel a sign-in. |
| `POST /accounts/{slot}/logout` | Sign the account out. |
| `DELETE /accounts/{slot}` | Delete the account with its sign-in and sessions. |
| `POST /v1/chat/completions` | Chat completion. The body adds `accounts`, the allowed slots in preference order. |

Errors are `{"error": {"code", "message", "account", "reset_at"}}`. Codes: `invalid_request`, `not_signed_in`, `rate_limit`, `billing`, `overloaded`, `busy`, `not_ready`, `not_found`, `upstream_error`. A failure after the stream started arrives as a `data: {"error": ...}` event.

## Development

```sh
go vet ./...
go test -race ./...
```

A tag `vX.Y.Z` publishes `ghcr.io/theslopmachine/llm-router-asterisk-bridge:vX.Y.Z`. The release summary shows the digest to pin in the plugin.
