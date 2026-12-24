# Gemini-Web2API

[简体中文](README.md) | [English](README.en.md)

Convert Google Gemini Web into OpenAI, Claude, and Gemini compatible APIs.

## Features

- **OpenAI compatible**: `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/files`, `/v1/audio/*`, `/v1/videos`, `/v1/models`
- **Claude compatible**: `/v1/messages`, Files API
- **Gemini compatible**: `/v1beta/models/{model}:generateContent`, `:streamGenerateContent`, `:predictLongRunning`, Files API
- **Streaming**: streams text and reasoning deltas; each protocol's thinking controls map to the official Low, Medium, and High levels, and a model name can also carry a suffix such as `(high)`, `(low)`, `(-1)`, or `@think=high` to set the thinking level
- **Structured output**: OpenAI `response_format`, Anthropic `output_format`, and Gemini `responseSchema` and `responseFormat` (including `text/x.enum` enums) constrain the answer with a JSON Schema
- **Function tools**: function tools in all four protocols are bridged through the web prompt; text the model writes before a call is returned with the call, and an unparseable call is retried on another account before any output is visible
- **Images**: supports multimodal input, image generation, and image editing; generated images are returned at full size through the official "Download full size image" request
- **Official tools**: Create video, Create music, Canvas, Deep Research, Guided Learning, and Task mode are available as separate model IDs
- **Multi-account balancing**: schedules Google accounts by model availability; usage limits cool down only the affected model and rate limits cool down the whole account, with configurable concurrency and routing strategy
- **Guest session**: when no account is available, serves the models the Gemini website offers without sign-in (without website tools or attachment uploads) through a signed-out session; ready accounts are always preferred
- **Console and desktop app**: the web console shows ready-made client configuration, live logs, active requests, usage and cost statistics, account import and management, the model catalog, settings, and a playground; desktop apps for Windows, macOS, and Linux add a tray icon, single instance, and launch at login
- **Run logs**: colored columnar console logs that record each request's start, account selection, uploads, first output, account switches, waits, and completion
- **Request ledger**: SQLite stores per-request usage, with statistics by model, account, and protocol and cost estimates at Gemini API prices
- **Gems**: each account's own Gems and Google's pre-made Gems are available as `gem-<Gem ID>` model IDs
- **Proxy pool**: multiple HTTP, HTTPS, SOCKS4 and SOCKS5 proxies form a pool; each account stays bound to one of them, proxies are checked periodically, and accounts move automatically when their proxy fails; fixed per-account proxies, direct connections and the system proxy are supported
- **Local tools**: after you turn them on in the admin console's Local tools page, clients that choose a `-task-local` model (such as `gemini-helium-task-local`) let the model on the Gemini website list, read, search, write and edit a local folder you pick; see [Local tools](#local-tools)
- **Model aliases**: maps external model names to current Gemini models
- **Protocol-only runtime**: runs without a browser or frontend scripts after account setup

## Models

| Model ID | Name | Website description / capability | Input window | Default |
| --- | --- | --- | ---: | --- |
| `gemini-4-hydrogen` | 4 Hydrogen | All-around help | 32,768-1,048,576 | Yes |
| `gemini-4-carbon` | 4 Carbon | Most complex work | 32,768-1,048,576 |  |
| `gemini-4-neon` | 4 Neon | Deeper analysis | 32,768-1,048,576 |  |
| `gemini-auto` | Auto | Adapts to your needs | 32,768-1,048,576 |  |
| `gemini-3.5-flash-lite` | 3.5 Flash-Lite | Official Temporary Chat model (never saved to website history; currently shares `gemini-auto` path and verifies the upstream model name) | 32,768-1,048,576 |  |
| `gemini-4-hydrogen-task`, `gemini-4-carbon-task`, `gemini-4-neon-task` | Task | Tasks performed on your behalf |  |  |
| `gemini-default` | Default | Each account's official default model |  |  |
| `gemini-3.1-flash-image` | Nano Banana 2 | Image generation and editing |  |  |
| `gemini-gif` | GIF | Animated GIF generation and editing (Create image) |  |  |
| `gemini-video-gif` | Video GIF | Animated GIF generation (Create video) |  |  |
| `gemini-video` | Video | Video generation |  |  |
| `gemini-music` | Music | Music generation |  |  |
| `gemini-canvas` | Canvas | Documents and code (hidden by default; toggle on Models page) |  |  |
| `gemini-deep-research`, `gemini-<model>-deep-research` | Deep Research | Research reports (selectable per account catalog model) |  |  |
| `gemini-guided-learning` | Guided Learning | Guided learning (hidden by default; toggle on Models page) |  |  |

- **Model catalog**: at startup the service reads each account's live Gemini Web model catalog and official tools; `/v1/models` is the runtime source of truth. IDs are derived from the model names in the website menu, the website's usage descriptions become `description`, and new models appear automatically; model IDs may carry a `models/` or `google/` prefix. The Temporary Chat model entry is derived from the model name each account's Temporary Chat most recently returned (initially `3.5 Flash-Lite`) and persisted in `data/requests.db`; if the reported name changes, that request returns an error and updates the entry name, and the entry is omitted when the name matches a model already in that account's menu
- **Visible models**: the Models page in the console toggles whether each model is exposed in the API, writing `HIDDEN_MODELS` back to `.env` and taking effect immediately; `gemini-canvas`, `gemini-guided-learning`, and Google pre-made Gems (`predefined-gems`) are hidden by default while custom Gems, regular models, and newly added upstream models stay open; hidden models are omitted from `/v1/models` and return 403 stating the model is closed in settings
- **Model renames**: after the website renames a model, the old ID keeps working and follows the new ID to whatever model the website currently serves under it (across subscription tiers, and for accounts imported before or after the rename); the new ID also works on accounts that have not loaded the new catalog yet; `/v1/models` lists the other name with `alias_of` pointing to its ID; only when both the name and the model in a position change is the model retired, and its old ID never points to another model. Renames are stored in `data/requests.db` and survive restarts, and old IDs in `MODEL_MAPPING`, `MODEL_ACCOUNTS`, and `FIRST_EVENT_HEDGE_MODELS` keep working
- **Subscription tiers**: a model that only a higher subscription tier offers returns 403 with the required tier and the current accounts' tiers
- **Catalog fields**: `available_account_count` is the number of usable accounts, `default` marks the default model, and `thinking_levels` lists the available thinking levels
- **Tool models**: tool IDs appear only for accounts that have the corresponding official tool and run on that account's official default model
- **Images**: the image IDs work with conversational image requests and `/v1/images/*` (`n` up to 10); `size` and `imageConfig.aspectRatio` support 1:1, 9:16, 3:4, 4:3, 16:9, 2:3, 21:9, 1:8, and 8:1 (`gemini-gif` and `gemini-video-gif` snap to 16:9 or 9:16)
- **Video**: for video IDs, `imageConfig.aspectRatio` supports landscape 16:9 and portrait 9:16
- **Chat history**: chat models that offer thinking levels, such as Helium, Neon and Carbon, as well as Task, Deep Research, animated GIF, music, and video requests, use saved chats (Gemini's Temporary Chat answers with 3.5 Flash-Lite in place of models that offer thinking levels); `gemini-auto` and image generation use Temporary Chat (Gemini currently answers `gemini-auto` with 3.5 Flash-Lite); with `GEMINI_SAVE_HISTORY=false` (the default), saved chats appear in the website history first and are deleted once generation has ended for over a minute, no request is running in them and their continuation has expired (after `SESSION_TTL` with `GEMINI_CONTINUE_SESSION=true`); all of them are deleted when the service stops, any left over are deleted after the next start, and they cannot be continued after a restart (Task chats are deleted together with their task records)
- **Deep Research**: the research plan and progress are returned as reasoning and the report as text, with the report's citations returned as web sources in each protocol's citation fields; a run usually takes over ten minutes, so set the client request timeout longer than that; `deep-research*` agents in `/v1beta/interactions` map to `gemini-deep-research` (the web interface has no separate Deep Research Max tier)
- **Quotas**: context windows, model access, and quotas depend on the account's plan and region; account usage is shown on the admin Accounts page
- **Token usage**: text input, visible output, and reasoning summaries are counted with a local Gemini tokenizer; the token counting endpoints estimate images, audio, video, and PDFs with the Gemini API counting rules

## Quick Start

### System requirements

- **Windows desktop app**: Windows 10 or later (64-bit); the window uses the system WebView2 runtime, and without WebView2 the service still runs and the console opens in the default browser
- **macOS desktop app**: macOS 13 or later, universal for Apple silicon and Intel
- **Linux desktop app**: x86_64 or arm64 with GTK 3 and WebKitGTK 4.1: on Ubuntu 22.04 run `sudo apt install libwebkit2gtk-4.1-0` first; Ubuntu 24.04, Debian 12, and newer desktop systems include it
- **CLI build and Docker**: no extra dependencies
- **Running from source**: Go 1.27.4 or later, Node.js 22.22+ or 24+, and pnpm

### One-click Windows start

Download the `windows-amd64.zip` package from [Releases](https://github.com/Mag1cFall/Gemini-Web2API/releases), extract it, and double-click `gemini-web2api.exe`:

- The console opens in a desktop window that uses the system WebView2 runtime; the app stays in the tray after the window closes, and the tray menu copies the API address and toggles launch at login
- The window runs in its own process; if it fails and exits, the API and the tray keep running and the window can be reopened from the tray
- Double-clicking `gemini-web2api.exe` again brings back the running window
- Import accounts from local Chrome, a fingerprint browser, cookies, or remote pairing on the console's Import account page
- `.env`, `auth/`, and `data/` all live in the folder containing `gemini-web2api.exe`

To run commands from cmd or PowerShell, write them as `cmd /c start /wait gemini-web2api.exe <arguments>` so the prompt returns after the program exits:

```powershell
cmd /c start /wait gemini-web2api.exe --help
cmd /c start /wait gemini-web2api.exe setup --email "name@example.com"
```

### macOS and Linux desktop app

Download the desktop build for your system from [Releases](https://github.com/Mag1cFall/Gemini-Web2API/releases):

| System | Package | Data directory |
| --- | --- | --- |
| macOS | `desktop-…-darwin-universal.tar.gz` | `~/Library/Application Support/Gemini-Web2API` |
| Linux | `desktop-…-linux-amd64.tar.gz` or `desktop-…-linux-arm64.tar.gz` | `~/.config/Gemini-Web2API` |

- Every desktop build is portable: on macOS, extract it and open `Gemini-Web2API.app`; on Linux, extract it and run `gemini-web2api`, installing `libwebkit2gtk-4.1-0` first on Ubuntu 22.04
- The macOS app is ad-hoc signed; if the system blocks the first launch, click Open Anyway under System Settings → Privacy & Security, or run `xattr -dr com.apple.quarantine Gemini-Web2API.app` in Terminal and open it again
- The desktop app opens the console in a window; on macOS, closing the window leaves only the menu bar icon and hides the Dock icon, and the menu bar icon or reopening the app brings the window back; on Linux, closing the window quits the app
- The tray and menu bar menu copies the API address and toggles launch at login, and follows the console language
- Import accounts from local Chrome, a fingerprint browser, cookies, or remote pairing on the console's Import account page
- `.env`, `auth/`, and `data/` live in the data directory listed above

### Manual start

Build the console frontend, then the executable:

```bash
pnpm -C web install
pnpm -C web build
go build -tags nomsgpack -o gemini-web2api.exe ./cmd/gemini-web2api
```

On first use on Windows, run the interactive setup to import accounts already signed into the local Chrome installation; other import methods are in the next section:

```powershell
.\gemini-web2api.exe setup
```

Daily startup is:

```powershell
.\gemini-web2api.exe
```

The default auth directory is `auth`, and the default listener is `127.0.0.1:8007`. While the service is running, import accounts on the console's Import account page; when the `auth` directory that setup would write to is in use by a running service, setup exits with a message.

### Importing accounts from the command line

Setup writes the account to `auth/<account>/storage-state.json` and verifies the live model catalog. How each import method renews is described in [Accounts and sign-in state](#accounts-and-sign-in-state).

Select an account signed in to Chrome directly. When a profile is signed in to several Google accounts, each account is listed and imported separately:

```powershell
.\gemini-web2api.exe setup --email "name@example.com"
```

Paste the one-line value of a request's `Cookie` header:

```powershell
.\gemini-web2api.exe setup --cookie "SAPISID=...; __Secure-1PSID=..."
```

Import Playwright `storage-state.json`, browser-exported cookie JSON, and Netscape `cookies.txt` files with `--cookie-file`, or paste them, choose the file, or drop it onto the box in the console's Import from cookie form, which also accepts a Copy as cURL command from DevTools:

```powershell
.\gemini-web2api.exe setup --cookie-file storage-state.json
```

Import directly from a browser running with a remote debugging port (Chromium CDP or Firefox WebDriver BiDi, such as a fingerprint browser). Only Google cookies are read; the address accepts `host:port`, `http(s)://`, or `ws(s)://`:

```powershell
.\gemini-web2api.exe setup --cdp 127.0.0.1:9222
```

- Without `--id`, `--cookie`, `--cookie-file`, and `--cdp` name the account after the signed-in email
- A `storage-state.json` that includes `accounts.google.com` session cookies automatically obtains `gemini.google.com` `OSID` cookies during initialization

When the cookies come from a browser signed in to several Google accounts, select the account with `--authuser`, the `N` in `gemini.google.com/u/N/app` (default 0). The console's fingerprint browser and cookie imports list the signed-in accounts automatically:

```powershell
.\gemini-web2api.exe setup --cookie-file cookies.txt --id account-name --authuser 1
```

> **Give one set of sign-in cookies to one service only**: while running, the service rotates sign-in cookies (`__Secure-1PSIDTS`) every 10 minutes. When the same login session cookies are also used by another running service, rotation signs out the other side. Migrate the session, or sign in separately to get an independent session before importing.

When the service runs on a server without Chrome, generate a pairing token on the console's Import account page, then run the command below on a computer signed in to Chrome to upload accounts to the server:

```powershell
.\gemini-web2api.exe setup --email "name@example.com" --remote https://example.com
```

- The token is read from standard input
- Remote addresses other than the local machine require HTTPS; through an SSH tunnel such as `ssh -L 8007:127.0.0.1:8007 <server>`, use `http://127.0.0.1:8007`
- After uploading Chrome-imported accounts, `setup --remote` stays running on the source computer to renew and upload fresh sessions before expiry; if closed, resume renewal with `setup --remote <url> --renew`

### Optional configuration

The executable automatically reads `.env` from the current directory. Setup and the daily service share the same `PROXY`. Write `.env` from the repository's [`.env.example`](.env.example) only when configuration needs to change.

```dotenv
# Use Gemini Temporary Chat; requests that need a saved chat are deleted from website history after they finish
GEMINI_SAVE_HISTORY=false

# Local 2API access keys, comma-separated
PROXY_API_KEY=

# Proxy pool, comma-separated; HTTP, HTTPS, SOCKS4 and SOCKS5
PROXY=
```

### Docker

```bash
docker compose up -d
```

- `docker-compose.yml` uses `ghcr.io/mag1cfall/gemini-web2api:latest` and mounts the data directory at `./data`, which holds `.env`, `auth/`, and the request ledger
- Set `PROXY_API_KEY` when the port is reachable from other hosts; opening the console from outside the container requires `ADMIN_AUTH_ENABLED=true` and `ADMIN_PASSWORD`
- Add accounts with the console's cookie import or remote pairing, or copy `auth/<account>/` from another computer to `data/auth/`
- Run `docker compose restart` after editing `data/.env`; settings in the `environment` section of `docker-compose.yml` are set by the container environment and are read-only in the console
- The container time zone defaults to UTC, which log timestamps and daily usage rollups follow; for a local time zone add a zone name such as `TZ: Asia/Shanghai` to `environment` in `docker-compose.yml`

## Accounts and sign-in state

- **Chrome import**: setup scans local Chrome accounts and briefly starts an isolated temporary Chrome process to read the App-Bound master key; existing Chrome windows and profiles remain untouched. The import saves the OAuth renewal material and device-bound session parameters needed to renew cookies after Chrome exits, and the account renews automatically when its session expires
- **Fingerprint browser import**: connects to a Chromium or Firefox-based browser with a remote debugging port and reads only Google cookies; works while those cookies remain valid and cannot perform OAuth renewal, so import again after they expire
- **Cookie import**: works while those cookies remain valid and cannot perform OAuth renewal; import again after they expire
- **Cookie rotation**: while running, the service rotates each account's sign-in cookies every 10 minutes, as the Gemini website does, and refreshes the device-bound session of Chrome-imported accounts with the local device key before its bound cookies expire. Cookies that change in a response are written back to `auth/<account>/storage-state.json` and reused after a restart
- **Linux and macOS**: a copied `auth` directory works. Accounts whose `storage-state.json` has `wrappedBindingKey` (renewal material bound to the original device) work until their cookies expire and can be kept renewed from the original Windows device with `setup --remote`; other Chrome-imported accounts renew automatically on any system

## Proxy

`PROXY` is the proxy pool, comma-separated, for example `PROXY=socks5://127.0.0.1:1080,http://user:pass@10.0.0.2:7890`. Supported schemes are `http`, `https`, `socks4`, `socks4a`, `socks5` and `socks5h`. In the console, edit it one proxy per line under Settings → Service → Egress proxy; changes apply on save.

- **Assignment**: accounts without a fixed proxy and the guest session each stay bound to one proxy; a new account goes to the proxy with the fewest accounts, the earlier one in the list on a tie. When the proxy list changes, accounts are rebalanced with the fewest moves
- **Checks**: at startup, every 5 minutes, when an account fails to connect, and when you click Check now in the console, the service requests the Gemini home page through each proxy; a proxy blocked by the Google CAPTCHA page is paused for 2 hours and skipped by checks meanwhile
- **Failover**: accounts on an unavailable proxy move to an available proxy and re-initialize; when every proxy is unavailable, accounts keep their proxy
- **Status**: the proxy pool card on the settings page shows each proxy's status, latency and the accounts using it
- **System proxy**: when `PROXY` is empty, the `HTTPS_PROXY` environment variable is used; without it, Windows uses the system proxy setting (per-protocol settings are taken in the order https, http, socks, and socks is SOCKS4); otherwise connections are direct

An account can also have a fixed proxy, which takes priority over the pool; `direct` makes that account connect without a proxy. Set it with Edit proxy on the account page, or when importing:

```powershell
.\gemini-web2api.exe setup --email "name@example.com" --proxy "socks5://127.0.0.1:1080"
```

The proxy given to `setup --proxy` or in the console import form is written to `geminiWeb2api.proxy` in the account auth file `auth/<account>/storage-state.json`. Without one, import requests go through a proxy from `PROXY` and the account gets a proxy from the pool at runtime. The proxy exit must be in a region where Gemini is available.

## Local tools

- **Turning on**: open the Local tools page in the admin console sidebar, switch it on, pick a working folder and save. The service starts an MCP server on this machine and, through a public endpoint, registers one custom app on the Gemini website for each account that can use it; `/v1/models` then lists a `-task-local` entry for each Task model (such as `gemini-helium-task-local`); local tools work with Task models only
- **Tools**: `list_dir`, `read_file`, `search_files`, `write_file` and `edit_file` only reach files inside the working folder, and `.env*`, `.ssh`, `*.pem`, `*.key` and the service's own `auth` folder are blocked; with "Allow shell commands" on there is also `run_command`, which starts in the working folder and can reach files outside it
- **Permissions**: read-only (list, read and search), confirm writes (each write waits on the Local tools page, where you expand its full content and allow or deny it), and auto-allow writes
- **Public endpoint**: by default a built-in free SSH reverse tunnel is used and switched before it expires; tool requests and results pass through the tunnel to Google. For sensitive folders, enter your own HTTPS endpoint as the custom public URL and reverse-proxy it to the local listen address (`127.0.0.1:8018` by default)
- **Output**: the website calls the tools, and calls and results are returned in each protocol's format: `mcp_calls` in Chat Completions, `mcp_call` in Responses, `mcp_tool_use` and `mcp_tool_result` in Anthropic Messages, and `mcpCalls` in Gemini; `-task-local` requests can also carry the client's own function tools
- **Accounts**: only accounts for which the website offers custom apps can be used; the Local tools page shows each account's registration status and why it is unavailable, plus recent calls and their errors. `-task-local` requests only go to accounts with a registered app, one at a time per account, without first-output hedging; turning local tools off or removing an account deletes that account's app from the website

## API Endpoints

### OpenAI compatible

```text
POST   /v1/chat/completions
POST   /v1/completions
POST   /v1/responses
GET    /v1/responses/{id}
DELETE /v1/responses/{id}
GET    /v1/responses/{id}/input_items
POST   /v1/responses/{id}/cancel
POST   /v1/responses/input_tokens
POST   /v1/responses/compact
POST   /v1/images/generations
POST   /v1/images/edits
POST   /v1/audio/speech
POST   /v1/audio/transcriptions
POST   /v1/audio/translations
POST   /v1/videos
GET    /v1/videos
GET    /v1/videos/{id}
GET    /v1/videos/{id}/content
DELETE /v1/videos/{id}
POST   /v1/videos/{id}/remix
POST   /v1/videos/extensions
POST   /v1/files
GET    /v1/files
GET    /v1/files/{id}
GET    /v1/files/{id}/content
DELETE /v1/files/{id}
GET    /v1/models
```

- **Responses**: stored in `data/requests.db` for 30 days by default and can be retrieved, have their input items listed, and be deleted; `store: false` skips storage. `background: true` returns `queued` immediately for later polling or cancellation
- **Continuation**:
  - By default every request starts a new web conversation with the full conversation: Responses `previous_response_id` fills in the earlier turns from the stored response chain and returns 404 when that response is not stored; `conversation` fills them in from the responses stored under that ID and starts a new conversation when none are stored; the other continuation fields (`previous_response_id` and conversation IDs on Chat, Anthropic and Gemini, and the `X-Conversation-ID` header) return 400
  - With `GEMINI_CONTINUE_SESSION=true` (experimental), multi-turn conversations continue the web conversation of the previous turn, send only the new messages and return the conversation ID: `previous_response_id` and conversation IDs keep working across service restarts within `SESSION_TTL`, and clients that resend the full history continue the same web conversation when the history matches the previous answer
- **Files**: uploaded files are stored in `data/files/` and referenced from generation requests by `file_id`; `expires_after` sets the expiry by the OpenAI rules, `purpose=batch` files are deleted after 30 days by default, and when all files together exceed 4 GiB the oldest are deleted first
- **Speech**: `/v1/audio/speech` uses the website's read-aloud feature and returns mp3, opus, wav, flac, or pcm; `voice` and `speed` have no effect
- **Transcription and translation**: performed by the selected chat model
- **Video**:
  - `/v1/videos` uses `gemini-video`, and `input_reference` (`image_url` or `file_id`) in a JSON request becomes the first frame
  - Generated videos and thumbnails are kept for 48 hours, and the video object's `expires_at` is the expiry time
  - `remix` and `extensions` continue in the Gemini Web conversation of a completed video generated by this service, an extension returns the stitched full video, and `seconds` is the actual duration
- **Capabilities Gemini Web lacks**: the Embeddings, Moderations, and Realtime endpoints return 404 `model_not_found`

### Claude compatible

```text
POST   /v1/messages
POST   /v1/messages/count_tokens
POST   /v1/files
GET    /v1/files
GET    /v1/files/{id}
DELETE /v1/files/{id}
GET    /v1/models
```

`/v1/files` requests with an `anthropic-version` or `anthropic-beta` header follow the Anthropic Files API; messages reference them with `source.file_id`.

`/v1/messages` supports the `context_management` edits `clear_tool_uses_20250919`, `clear_thinking_20251015`, and `compact_20260112`; compaction has the same model write a summary that replaces the whole history.

### Gemini compatible

```text
POST   /v1beta/models/{model}:generateContent
POST   /v1beta/models/{model}:streamGenerateContent?alt=sse
POST   /v1beta/models/{model}:countTokens
POST   /v1beta/models/{model}:predictLongRunning
GET    /v1beta/operations/{id}
POST   /v1beta/interactions
GET    /v1beta/interactions/{id}
DELETE /v1beta/interactions/{id}
POST   /v1beta/interactions/{id}/cancel
POST   /v1beta/cachedContents
GET    /v1beta/cachedContents
GET    /v1beta/cachedContents/{name}
PATCH  /v1beta/cachedContents/{name}
DELETE /v1beta/cachedContents/{name}
POST   /upload/v1beta/files
GET    /v1beta/files
GET    /v1beta/files/{name}
DELETE /v1beta/files/{name}
GET    /v1beta/models
```

The same methods are also served under `/v1` (the default path of google-genai 3.x); `GET /v1/models` and `/v1/files` return the Gemini shape when the request carries `x-goog-api-key`, or `?key=` without `Authorization`.

Interactions are stored in `data/requests.db` for 30 days like Responses; `background: true` runs them in the background, and they can be retrieved as a stream, cancelled, and deleted. `cachedContents` are kept in service memory, expire after 1 hour by default, and are cleared when the service restarts; generation and token-count requests reference them with `cachedContent`.

`streamGenerateContent` without `alt=sse` returns a JSON array. Uploaded files are referenced with `fileData.fileUri`, and YouTube links are read as video content the same way as on the website. `predictLongRunning` uses `gemini-video`.

[Antigravity CLI](https://antigravity.google/docs/install?tab=cli) (`agy`) uses the Gemini API. Write `{"modelProvider": "gemini"}` to `~/.gemini/antigravity-cli/settings.json`, set the environment variables below and run `agy`; pick the model inside agy with `/model`:

```powershell
$env:GEMINI_API_KEY = "<PROXY_API_KEY>"
$env:GOOGLE_GEMINI_BASE_URL = "http://127.0.0.1:8007"
agy
```

### MCP

```text
POST   /mcp
```

MCP clients connect to `http://127.0.0.1:8007/mcp` over Streamable HTTP with the same authentication as the API. Tools: `web_search` (answers after a Google search and lists the sources), `generate_image` (creates or edits images), `generate_music`, `create_video_task` and `get_video_status`, `start_deep_research` and `get_deep_research`; each tool's `model` argument accepts the catalog models for that feature; when called with a `progressToken`, the two Deep Research tools wait for the report and send progress notifications until it is done.

### Service status

```text
GET  /readyz
```

### Authentication and account selection

Authentication accepts `Authorization: Bearer xxx`, `?key=xxx`, `x-goog-api-key`, and `x-api-key`. Without `PROXY_API_KEY`, only web pages opened from a local address can call the API from a browser; pages on other sites need a key configured on the service and sent with each request.

The `X-Gemini-Web2API-Account: <account ID>` request header routes the request to that account only, using the ID shown on the admin "All accounts" page, intersected with the accounts the API key may use: an unknown account returns 400, an account outside the API key's accounts returns 403, and a cooling or unavailable account returns an error that states the reason.

### Console

Open `http://127.0.0.1:8007/` in a browser for the console, which uses the `/api/*` endpoints.

- **Connect**: the Connect page lists the base URLs of the three protocols and ready-made configuration for Claude Code, Codex, OpenCode, OpenClaw, omp, Magpie, Cherry Studio, SillyTavern, and curl with the selected model, plus setup instructions you can paste into an AI agent such as Claude Code or Codex; Connection test lists models with the selected API key and sends the shortest request to the selected model, showing the result, duration, and error reason per request
- **Import accounts**: imports from local Chrome, a fingerprint browser running with a remote debugging port (auto-scans local ports or accepts a manual address, supports Chromium CDP and Firefox WebDriver BiDi, and reads only Google cookies), pasted cookies, or remote pairing; fingerprint browser and cookie imports list the signed-in accounts automatically; the import of the selected accounts runs in the background on the service and continues after you leave the page, which shows the progress and failure reason of each account; re-importing an account that is already imported keeps its disabled state, and keeps its fixed proxy when the proxy field is left empty
- **Warm up**: Warm up on the All accounts page sends one minimal generation request for each selected account and model and lists the result, duration, and failure reason per row; the requests appear in the request records; disabled accounts can be warmed up too and stay disabled afterwards
- **Listen port**: when the configured port falls inside a range reserved by Windows (Hyper-V, WSL2, Docker), the service listens on the next available port and the console shows the actual address at the top
- **Remote access**: only local connections are accepted by default; with `ADMIN_AUTH_ENABLED=true`, `ADMIN_PASSWORD`, and `LISTEN_ADDR` on an externally reachable address, other devices can sign in; after 5 consecutive failed sign-ins from one client, sign-in from that client returns 429 with `Retry-After` for 60 seconds
- **Reverse proxy**: the proxy must pass the browser's original `Host` header to the service and forward the client address in `X-Forwarded-For`; the client address forwarded by a reverse proxy on the same machine is used for the local-access check, sign-in rate limiting, and request records. The service also works under a subpath: open the console at that subpath and add the same prefix to client base URLs; when the proxy declares the subpath in `X-Forwarded-Prefix`, file URIs, video download URLs, and upload URLs carry that prefix. nginx example:

  ```nginx
  location /gemini/ {
      proxy_pass http://127.0.0.1:8007/;
      proxy_set_header Host $http_host;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Prefix /gemini;
      proxy_buffering off;
  }
  ```

- **Applying settings**:
  - Settings saved in the console are written back to `.env`, and values equal to the default are removed from it
  - The listen address, auth paths, and log format take effect after a restart, and everything else applies immediately
  - Invalid values in `.env` run with the default and are listed at the top of the settings page
  - Settings set by process environment variables or `--auth` and `--listen` show their source and are read-only
- **Online update**:
  - The About page shows the latest GitHub release and its notes; after confirmation the command-line and desktop builds download the package for the current platform, replace the executable, and restart into the new version, showing download progress meanwhile; the new version deletes the replaced files when it starts
  - Downloads go through the first proxy in `PROXY`, or the system proxy when it is unset
  - Docker deployments update with the image

## Example

```bash
curl http://127.0.0.1:8007/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "a model ID returned by /v1/models",
    "messages": [{"role": "user", "content": "Hello"}],
    "reasoning_effort": "medium",
    "stream": true
  }'
```

Use `http://127.0.0.1:8007/v1` as the OpenAI SDK base URL. Claude and Google GenAI SDKs use `http://127.0.0.1:8007`. Copy configuration for common clients from the Connect page in the console.

## Environment Variables

| Variable | Description | Default |
| --- | --- | --- |
| `GEMINI_SAVE_HISTORY` | Write conversations to Gemini Web history | `false` |
| `GEMINI_CONTINUE_SESSION` | Continue multi-turn conversations in the Gemini Web conversation of the previous turn and send only the new messages (experimental) | `false` |
| `TASK_THINKING` | Advertise the base Chat model's thinking levels on `-task` models and forward explicitly requested levels (experimental, deviates from official Task policy) | `false` |
| `NONSTREAM_KEEPALIVE` | Write a newline every 10 seconds while a non-streaming request waits for its result | `true` |
| `FAKE_STREAM` | Collect the complete result before sending a streaming response | `false` |
| `GEMINI_AUTH_STATES` | Auth file or directory, comma-separated | `auth` |
| `LISTEN_ADDR` | Service listener | `127.0.0.1:8007` |
| `OPEN_UI` | Open the console in the browser after CLI startup (`true` or `false`; explicit `--open-ui` takes precedence) | unset (opens when started without arguments) |
| `PROXY_API_KEY` | Local 2API access keys, comma-separated | empty |
| `PROXY` | Proxy pool, comma-separated | empty |
| `MODEL_MAPPING` | External model name to current model ID mapping | empty |
| `HIDDEN_MODELS` | Model IDs hidden from the API, comma-separated (`predefined-gems` hides all Google pre-made Gems; set empty to expose all models) | `gemini-canvas,gemini-guided-learning,predefined-gems` |
| `ACCOUNT_COOLDOWN` | Cooldown after an upstream account failure; upstream rate limits start at 1 minute and double on repeats, up to 10 minutes | `2m` |
| `SESSION_TTL` | Lifetime of explicit session state | `30m` |
| `INIT_TIMEOUT` | Per-account startup timeout | `20s` |
| `PER_ACCOUNT_CONCURRENCY` | Concurrent upstream requests per account; a request that has waited 1 minute for the first upstream output yields its slot, one per account at a time | `1` |
| `ROUTING_STRATEGY` | Routing strategy for requests without a session | `round-robin` |
| `LOG_LEVEL` | Log level: `debug`, `info`, `warn`, `error` | `info` |
| `LOG_FORMAT` | Console log format: `text` or `json` | `text` |
| `REQUEST_BODY_LOG` | Keep the latest 1000 request and response bodies in the ledger | `false` |
| `LOG_FILE` | Also write logs to `data/logs/gemini-web2api.log`, rotating every 10 MB | `true` |
| `LOG_MAX_TOTAL_MB` | Size limit of the log directory in MB; the oldest files are deleted beyond it, at least 20 | `500` |
| `ADMIN_AUTH_ENABLED` | Console sign-in | `false` |
| `ADMIN_USERNAME` | Console username | `admin` |
| `ADMIN_PASSWORD` | Console password | empty |
| `API_KEY_ACCOUNTS` | Accounts each API key may use, as `key:account\|account` items separated by commas | empty |
| `ACCOUNT_ORDER` | Account IDs that `fill-first` uses in turn among accounts with the same context window, separated by commas | empty |
| `MODEL_ACCOUNTS` | Accounts each model may use, as `model-id:account\|account` items separated by commas | empty |
| `FIRST_EVENT_HEDGE` | First-output backup request: `auto`, a wait in seconds, or `off` | `off` |
| `FIRST_EVENT_HEDGE_MODELS` | Model IDs that send first-output backup requests, separated by commas | `gemini-4-carbon` |
| `FIRST_EVENT_TIMEOUT` | Longest time a single attempt waits for its first upstream event after acquiring an account before cancelling and switching: `off` or positive integer seconds | `off` |
| `MAX_ACCOUNT_SWITCHES` | How many times one request may switch accounts after a non-quota error such as a 5xx or a dropped stream; `0` keeps the first account | empty (each available account is tried once) |
| `MAX_QUOTA_SWITCHES` | Maximum account switches on quota exhaustion or rate limits (429) within one request: `off` for unlimited, `0` to disable switching, or a positive integer | `off` |
| `ACCOUNT_SWITCH_INTERVAL` | Minimum wait in seconds from a failed attempt before switching to the next account within one request: `off` or positive integer seconds | `off` |
| `LOCAL_MCP_ENABLED` | Turns on local tools | `false` |
| `LOCAL_MCP_DIR` | Working folder that local tools can reach | empty |
| `LOCAL_MCP_MODE` | Local tools permissions: `readonly`, `confirm` (confirm writes) or `auto` (auto-allow writes) | `confirm` |
| `LOCAL_MCP_ALLOW_COMMAND` | Offers `run_command` under `confirm` and `auto` | `false` |
| `LOCAL_MCP_PUBLIC_URL` | Your own HTTPS public endpoint; when set, the built-in tunnel is not used | empty |
| `LOCAL_MCP_LISTEN_ADDR` | Local listener address (`host:port`) for the local workspace tools server; takes effect immediately after saving, and if the new address cannot be bound an error is recorded and the previous listener stays active | empty (`127.0.0.1:8018` with a custom public URL, random loopback port with the built-in tunnel) |

- `MODEL_MAPPING` takes comma-separated `alias:model-id` pairs
- Accounts that fail startup initialization retry at the `ACCOUNT_COOLDOWN` interval
- With `ROUTING_STRATEGY=round-robin`, requests rotate across accounts starting from a random position; with `fill-first`, the first idle account is preferred: accounts with the largest context window come first, accounts with the same window follow the `ACCOUNT_ORDER` order, and unlisted accounts follow in import order
- Keys missing from `API_KEY_ACCOUNTS` can use every account; listed keys use only their accounts and never the guest session
- Models missing from `MODEL_ACCOUNTS` can use every account; listed models pick only from their accounts, together with `API_KEY_ACCOUNTS`. The model details on the console's Models page can also set these accounts
- `MAX_ACCOUNT_SWITCHES` does not count usage limits or rate limits (controlled separately by `MAX_QUOTA_SWITCHES`, unlimited by default); once the switches are used up, dropped streams and 5xx errors before the first output are still regenerated on the same account up to 3 times
- `ACCOUNT_SWITCH_INTERVAL` applies only before switching to a different account, stops immediately if the client disconnects, and does not wait before same-account regeneration
- `FIRST_EVENT_HEDGE` sends the same request from another idle account when the original has not returned its first event for a while and uses whichever answers first; `auto` uses the p95 first-event wait of each model over the last 24 hours
- `FIRST_EVENT_TIMEOUT` times each attempt independently from acquiring an account until the first content event; when exceeded it cancels the attempt and switches accounts without cooling the account, counts toward `MAX_ACCOUNT_SWITCHES`, returns 504 when no switches remain, and excludes `background: true` requests; when combined with `FIRST_EVENT_HEDGE`, primary and backup attempts time independently and the timeout should exceed the hedge delay

The `--auth` and `--listen` flags override auth paths and the listener address; `--open-ui` takes precedence over `OPEN_UI` to control whether the console opens in the browser after startup, and when neither is set it defaults to on when the program starts without arguments.

## Documentation

- [Development and contribution](docs/development.md)
- [Gemini Web protocol reference](docs/protocol.md)
- [Capturing and realigning with the website](docs/upstream.md)
- [Runtime logs and request ledger](docs/logging.md)

## 📈 Star History

<a href="https://star-history.com/#Mag1cFall/Gemini-Web2API&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date" />
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=Mag1cFall/Gemini-Web2API&type=Date" />
  </picture>
</a>
