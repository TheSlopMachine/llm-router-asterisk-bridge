# llm-router-asterisk-bridge

Serves the sessions of an official agent CLI to an llm-router plugin. Each image runs one harness:

| Image | Harness | Accounts |
|---|---|---|
| `ghcr.io/theslopmachine/asterisk-claude` | Claude Code, the official CLI by Anthropic | Your Claude subscription |
| `ghcr.io/theslopmachine/asterisk-codex` | Codex, the official CLI by OpenAI | Your ChatGPT plan |
| `ghcr.io/theslopmachine/asterisk-opencode` | OpenCode, the open source agent CLI | None: its free models |

The plugin starts the image in a container and sends OpenAI-shaped chat requests to it. You never run it by hand.

## How it works

- **The harness is official and unmodified.** Claude Code is not in the image: at first start the bridge downloads the pinned build from `downloads.claude.ai` and checks it against the release manifest. Codex and OpenCode ship in the image, checked against their release digests at build time.
- **Sign-in happens in the harness.** Claude Code runs `claude auth login` in a terminal: you paste the code from claude.ai into the dashboard form. Codex starts a device sign-in: you enter the code on the OpenAI page. The sign-in stays in the account's directory. The bridge never reads it.
- **No built-in tools.** Claude Code starts with `--tools ""` and `--restricted`. Codex runs with its tool features off and a read-only sandbox. OpenCode runs an agent that denies every tool but the relay tools. It still lists `read`, allowed only on a path that never exists, because the free OpenCode gateway answers a request without `read` with a false free usage limit. A session that uses any other tool ends at once.
- **Client tools arrive over MCP.** Each conversation gets a loopback MCP server with the client's tools. A tool call waits until the client sends the tool result in its next request.
- **Conversations stay alive.** The next request of a conversation goes to the running session. A finished reply is also recorded, so a later request resumes it in a fork where the harness can: Claude Code and Codex.
- **Many accounts.** A request lists the allowed accounts. An account that hits a limit, loses its sign-in or runs out of credit before the reply starts gives way to the next one.

Use it only with your own accounts, for yourself. Do not give other people access to it.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `ASTERISK_HARNESS` | set by the image | `claude`, `codex` or `opencode`. |
| `ASTERISK_TOKEN` | required | Bearer token of the API, at least 32 characters. |
| `ASTERISK_CLAUDE_VERSION` | required for `claude` | Claude Code version to install, `MAJOR.MINOR.PATCH`. |
| `ASTERISK_DATA_DIR` | `/data` | Binaries, accounts, sessions and the session index. |
| `ASTERISK_LISTEN` | `:8080` | API address. |
| `ASTERISK_RELAY_PORT` | `8081` | Loopback port of the MCP relay. |
| `ASTERISK_MAX_LIVE_PER_ACCOUNT` | `4` | Live sessions per account. |
| `ASTERISK_IDLE_SECONDS` | `1800` | Idle time before a live session closes. |
| `ASTERISK_TOOL_WAIT_SECONDS` | `1800` | Time a tool call waits for the client's result. |
| `ASTERISK_SESSION_DAYS` | `7` | Age at which session records are deleted. |
| `ASTERISK_ANONYMIZE_TOOLS` | `false` | Replace client tool names with neutral aliases (`tool_01`, `tool_02`, ...) by default. |
| `ASTERISK_DOWNLOAD_URL` | `https://downloads.claude.ai/claude-code-releases` | Claude Code release server. |

## API

Every route needs `Authorization: Bearer <ASTERISK_TOKEN>`.

| Route | Purpose |
|---|---|
| `GET /health` | Harness, version, install state and live sessions per account. |
| `GET /models?accounts=a,b` | Models the harness offers these accounts, as llm-router model cards. |
| `GET /accounts/{slot}` | Sign-in status of an account. |
| `GET /accounts/{slot}/models` | Models the harness offers the account. |
| `GET /accounts/{slot}/limits` | Latest limit windows the harness reported for the account (see below). |
| `POST /accounts/{slot}/login` | Start a sign-in. The `prompt` names the page to open and, for a device sign-in, the code to enter. |
| `GET /accounts/{slot}/login` | Progress of the sign-in: `waiting`, `succeeded`, `failed` or `none`. |
| `POST /accounts/{slot}/login/code` | Send the code from the sign-in page: `{"code": "..."}`. |
| `DELETE /accounts/{slot}/login` | Cancel a sign-in. |
| `POST /accounts/{slot}/logout` | Sign the account out. |
| `DELETE /accounts/{slot}` | Delete the account with its sign-in and sessions. |
| `POST /v1/chat/completions` | Chat completion. The body adds `accounts`, the allowed slots in preference order. |

Errors are `{"error": {"code", "message", "account", "reset_at", "window"}}`. `window` names the limit window a `rate_limit` hit, as in the limits list. Codes: `invalid_request`, `not_signed_in`, `rate_limit`, `billing`, `overloaded`, `busy`, `not_ready`, `not_found`, `upstream_error`. A failure after the stream started arrives as a `data: {"error": ...}` event.

### Limit windows

`GET /accounts/{slot}/limits` answers `{"account", "windows": [...]}`. The bridge keeps the windows in memory, from the events the harness sends during a reply and from limit failures. The list is empty after a start until the account serves a request. A window whose reset time passed is left out.

| Field | Meaning |
|---|---|
| `name` | Codex: `primary` or `secondary`. Claude Code: the rate limit type it reports, such as `five_hour`, or `subscription` when it names none. OpenCode: `free`. |
| `status` | Claude Code: `allowed`, `allowed_warning` or `rejected`. The others: `rejected` after a limit failure. |
| `used_percent` | Codex: share of the window used, 0 to 100. |
| `utilization` | Claude Code: the utilization it reports, as sent. |
| `window_minutes` | Codex: length of the window. |
| `resets_at` | Unix time the window resets, when known. |
| `updated_at` | Unix time of the report. |

A chat answer lists the accounts that failed before the serving one in `account_failures`: in the unary body, in an error body, and in the last stream event before `[DONE]`.

## Development

```sh
go vet ./...
go test -race ./...
docker build --target codex .
```

A tag `vX.Y.Z` publishes the three images under that tag. The release summary shows the digest to pin in each plugin.
