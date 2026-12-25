# Strandock

[English](README.md) · [한국어](README.ko.md) · [Releases](https://github.com/neuwcodebox/strandock/releases)

![Strandock connects an AI client to multiple Windows and Linux workers; choose an agent, model and effort, then execute and resume a thread, retrieve results, and manage worker updates.](docs/assets/strandock-overview.svg)

**Give your AI access to the machines you already own.**

Strandock is a self-hosted platform that lets an AI assistant or automation delegate work to AI agents running on your PCs and servers. Connect your machines once, choose the right worker for each job, and return to the same thread whenever you need to continue.

It works with MCP clients such as ChatGPT, as well as HTTP APIs and the command line. Work runs on the selected machine using its installed agent, tools, and provider account.

## What can you do with it?

- Ask ChatGPT to check a service on a Linux server and summarize its health.
- Send a build or GPU-dependent task to your Windows workstation while you're away.
- Delegate a long-running data-processing job to a separate machine, then continue the conversation later.

You don't have to open a remote terminal or keep the client connected while the agent is working.

## How it works

1. **Connect your machines.** Run a Strandock worker on each PC or server. The workers register their names, capabilities, providers, and available models with a central server.
2. **Delegate a thread.** Your AI discovers available workers and sends a request to the machine and agent you choose. Strandock creates a dedicated workspace and starts the native agent session.
3. **Get the result.** Check progress, receive events, answer questions when necessary, and retrieve output files. Resume the same thread to build on previous work.

Strandock manages execution and connections; it is not a replacement AI model or coding agent. It doesn't require a specific repository or development workflow.

## Features

- **Bring your own machines:** Windows (x64) and Linux (x64/ARM64), with automatic reconnection.
- **Choose your agent:** Codex App Server and Claude Agent SDK adapters; multiple providers per worker, with model and reasoning-effort selection where supported.
- **Persistent threads:** Start, inspect, steer, interrupt, and resume work through one API. Each thread has its own workspace and file retention policy.
- **Background execution:** Submit work asynchronously and retrieve results later. Questions, approval requests, failures, and results are reported as events; signed webhooks can deliver notifications.
- **Simple operations:** A Docker image for the server, installers and auto-start for workers, and signed automatic worker updates.
- **Flexible access:** MCP over Streamable HTTP with OAuth or bearer tokens, HTTP API, and CLI. Direct execution and draft-only access are separated.

## Getting started

### 1. Deploy the server

Use the published Docker image; you don't need to clone or build the project.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

Edit `.env` before starting:

| Variable | Purpose |
| --- | --- |
| `STRANDOCK_PUBLIC_URL` | Canonical external HTTPS URL used by workers, clients, and operator passkeys |
| `STRANDOCK_ADMIN_TOKEN` | Worker enrollment, CLI administration, and operator passkey setup and recovery |
| `STRANDOCK_CLIENT_TOKEN` | Direct thread execution and inspection |
| `STRANDOCK_DRAFT_TOKEN` | Draft creation and inspection without execution |

Generate a different strong random value for each token (for example, with `openssl rand -hex 32`). The Compose file binds the server to localhost; configure an HTTPS reverse proxy for external access. Server state is persisted in a Docker volume.

```sh
docker compose up -d
docker compose exec strandock strandock admin code
```

The last command creates a one-time worker enrollment code, valid for 15 minutes.

### 2. Register a worker

On the machine that will execute work, run the installer corresponding to your server's [release](https://github.com/neuwcodebox/strandock/releases). The commands below use the latest release; replace `latest/download` with `download/v<version>` for a pinned version.

**Linux (amd64 / arm64)**

```sh
installer=$(curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/install.sh) && sh -c "$installer" --
```

**Windows (amd64, PowerShell)**

```powershell
$installer = New-TemporaryFile
try {
    Invoke-WebRequest -UseBasicParsing 'https://github.com/neuwcodebox/strandock/releases/latest/download/install.ps1' -OutFile $installer.FullName -ErrorAction Stop
    & ([scriptblock]::Create((Get-Content -LiteralPath $installer.FullName -Raw -Encoding UTF8)))
} finally {
    Remove-Item -LiteralPath $installer.FullName -Force
}
```

Enter the server URL, worker name, description, workspace root (or accept the default), and enrollment code. The installer verifies the binary, registers the worker, configures automatic startup, and runs diagnostics.

Windows uses a login scheduled task; Linux uses a systemd user service. Enable linger on Linux if the worker should start at boot without an interactive login.

Install and authenticate the AI agents you want to use under the worker's OS account:

| Agent | Setup |
| --- | --- |
| Codex | Install the Codex CLI with App Server support and sign in. Registered by default. |
| Claude Code | Install and configure the [Claude Agent SDK bridge](providers/claude). |

Both agents can be configured on a single worker. Provider capabilities vary; see the [verification notes](docs/PLAN.md) for the tested scope.

```sh
strandock worker doctor
strandock worker service status
```

### 3. Connect your AI

**MCP (recommended for AI assistants)**

Add the server to any compatible remote MCP client:

- URL: `https://your-server.example/mcp`
- Transport: Streamable HTTP
- Authentication: OAuth (PKCE) or a bearer token

For ChatGPT, choose OAuth and generate a short-lived connection code with `strandock admin mcp-code` on the server. Use the code once on the authorization screen. The resulting credentials are scoped to MCP, not server administration.

After connecting, try asking your AI:

> List my workers. Use the Linux server to check whether a service is healthy.

No separate chat UI is required.

**CLI / HTTP**

Download the matching Strandock executable from [Releases](https://github.com/neuwcodebox/strandock/releases). Set `STRANDOCK_SERVER` to your server URL and `STRANDOCK_TOKEN` to the direct execution token.

```sh
# Discover workers and their available agents and models
strandock thread workers

# Start a thread
strandock thread start --worker WORKER_ID --provider codex --prompt "Check the health of this server"

# Inspect its progress and result
strandock thread read --id THREAD_ID

# Continue the same thread
strandock thread resume --id THREAD_ID --prompt "Investigate any problems you found"
```

Thread creation returns a thread ID and an execution ID. A resumed thread uses its original worker and provider. Use `--help` for options, `--json` for automation, and `strandock thread read-file --id ARTIFACT_ID --output result.txt` to download a requested artifact. The [technical design](docs/TECH.md) describes the HTTP API.

### Review drafts and provider requests

1. Open **Manage operator access** from a review link, or visit `/operator` under your configured public URL. Enter the administrator token and a device name, then select **Register passkey**. Follow the Windows Hello or phone fingerprint, face recognition, or PIN prompt.
2. Open the original review link. A signed-in browser shows the draft or provider request immediately. Otherwise, select **Sign in with a passkey** to return to that review. The link identifies the request without authenticating anyone or starting an execution.
3. Check the draft content, revision, and expiration, then select **Approve and execute**. For a provider question or permission request, submit the specific answer or decision. Sessions expire after 30 minutes of inactivity or 12 hours total. Work that has already been submitted continues.

To add a device, open the same operator page on that device and register another named passkey using the administrator token. You can also use a passkey already synced by your device's credential manager. Select **Sign out** on the operator page to end the current session. If a device is lost, sign in on another device and remove the lost passkey using the token. Without another passkey, use the token to remove all passkeys and register again. Recovery actions also sign out all browsers. Each review still offers token-based access for that request, and the administrator token works for the CLI.

Use the exact HTTPS domain, port, and path prefix from `STRANDOCK_PUBLIC_URL` in your browser. The reverse proxy should terminate TLS and strip the configured path prefix before forwarding to Strandock. Changing the public origin requires enrolling passkeys at the new address.

## Operating Strandock

- **Updates:** Set `STRANDOCK_VERSION` in `.env` to the release you want and run `docker compose pull && docker compose up -d`. Workers verify signed update manifests and checksums and update at a safe point.
- **Worker settings:** Defaults are 32 concurrent executions, 20 GiB of workspace storage, and 30 days of inactive file retention. Change worker settings with `strandock worker configure worker`; provider changes take effect once active work finishes. Use `strandock worker service restart` when needed.
- **Events:** Register signed webhook notifications with `strandock admin hook --id default --url https://receiver.example/hook` after configuring `STRANDOCK_WEBHOOK_SECRET`. Receivers verify event IDs, timestamps, and HMAC signatures.
- **Trust:** Workers run agents with the permissions of their OS user. Keep direct execution credentials private and use draft-only access when an operator must authorize execution. Configure HTTPS and your provider accounts on trusted machines.
- **Retention and backup:** Running and protected workspaces are not cleaned up. Back up the server data volume while stopped, and preserve worker configuration, local state, workspace files, and native provider session data. Automatic migration of a thread to a different machine is not supported.

A completed AI turn may still have background work running; Strandock reports it separately. End the remaining execution before resuming the thread.

## Documentation

The engineering documents are currently in Korean:

- [Requirements](docs/SPEC.md)
- [Technical design](docs/TECH.md)
- [Development and verification](docs/PLAN.md)

## Development

Strandock's server and worker are written in Go. The provider abstraction and adapters are in [`internal/provider`](internal/provider); the [Claude bridge](providers/claude) uses the official Node.js Agent SDK.

```sh
go build -o strandock ./cmd/strandock
go test ./...
docker compose -f compose.yaml -f compose.dev.yaml up -d --build
```

The operator browser test runs an isolated HTTPS reverse proxy and a Chromium virtual authenticator. Install it with `python -m pip install playwright==1.66.1` and `python -m playwright install chromium`, then run `STRANDOCK_TEST_CHROMIUM=1 go test ./internal/server -run TestOperatorPasskeyChromium -count=1`. In PowerShell, set `$env:STRANDOCK_TEST_CHROMIUM = '1'` before the Go command.

The [release workflow](.github/workflows/release.yml) publishes multi-architecture server images, signed workers, installers, and Compose examples. Maintainers configure `STRANDOCK_SIGNING_KEY` before publishing and enable [public GHCR package downloads](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility).
