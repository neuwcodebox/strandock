# Strandock

[English](README.md) · [한국어](README.ko.md) · [Releases](https://github.com/neuwcodebox/strandock/releases)

![An AI client delegates work to Strandock workers on Windows and Linux and retrieves the results.](docs/assets/strandock-overview.svg)

Strandock is a self-hosted service for delegating work from an AI assistant or script to agents on your PCs and servers. Choose a worker and agent, submit a request, and come back for the result. Each thread has its own workspace and can be resumed on the original worker. The client can disconnect while work continues.

- Ask ChatGPT to check the health of a service on a Linux server.
- Send a build or GPU-dependent task to a Windows workstation while you are away.
- Delegate a long-running data-processing job to another machine and follow up in the same thread.

## Getting started

### 1. Deploy the server

Download the Compose file and environment template for a [release](https://github.com/neuwcodebox/strandock/releases). The server uses a published Docker image and stores its state in a volume.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

| Setting in `.env` | Purpose |
| --- | --- |
| `STRANDOCK_VERSION` | Server image tag. Use the matching release for worker installation. |
| `STRANDOCK_PUBLIC_URL` | External HTTPS URL used by workers and clients. |
| `STRANDOCK_CODEX_PERMISSIONS` | `native` (default) or `approve-for-me` for all Codex workers. |
| `STRANDOCK_ADMIN_TOKEN` | Enrollment, administration, and operator access. |
| `STRANDOCK_CLIENT_TOKEN` | Direct execution and inspection. |
| `STRANDOCK_DRAFT_TOKEN` | Draft creation and restricted inspection. |

The optional `approve-for-me` preset sets Codex's `approval_policy = "on-request"`, `approvals_reviewer = "auto_review"` and `sandbox_mode = "workspace-write"` using the official App Server on start and resume. Configure it once on the server (or use `strandock server --codex-permissions approve-for-me`); no worker login or config file edits are needed. Each accepted execution retains its selected preset during retries and recovery. Existing active work is not changed, older workers must update, and requests that still need an operator decision are relayed normally. Other providers and local Codex settings remain unaffected. On Windows, when no native sandbox backend is configured, Strandock supplies Codex's `windows.sandbox = "unelevated"` for these managed executions only; existing Windows backends are preserved.

Generate three independent random credentials, for example by running `openssl rand -hex 32` separately for each. Compose binds the server to loopback. Put an HTTPS reverse proxy in front of it and set the exact public address in `STRANDOCK_PUBLIC_URL`. If that address includes a path prefix, strip the prefix at the proxy before forwarding.

```sh
docker compose up -d
docker compose exec strandock strandock admin code
```

The enrollment code is valid for 15 minutes and can be used once.

### 2. Register a worker

On the machine that will run the agent, use the installer from the server's release. The examples use the latest release. For a pinned version, replace `latest/download` with `download/v<version>`.

**Linux (amd64 or arm64)**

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

Enter the server URL, worker name and description, workspace root or its default, and enrollment code. The installer verifies the executable, registers the worker, sets up automatic start, and runs diagnostics. Windows starts the worker at user logon. Linux uses a systemd user service. Enable linger if the user service should start at boot without a login.

Install and sign in to each provider under the worker's OS account. Codex uses the Codex CLI with App Server support and is configured by default. To use Claude Code, configure the optional [Claude Agent SDK bridge](providers/claude/README.md). A worker can offer both agents. Available models, reasoning settings, and controls depend on the provider.

```sh
strandock worker doctor
strandock worker service status
```

#### Separate the Codex session history (optional)

To keep delegated conversations out of your normal Codex desktop history, run the following command on the registered worker under its OS user account:

```sh
strandock worker login
```

On a headless worker use `strandock worker login --device-auth` (if device-code login is enabled for your ChatGPT account). The command uses the configured private Codex home or creates `codex` under the worker data directory, normally `%APPDATA%\strandock\codex` on Windows or `~/.config/strandock/codex` on Linux. Use `--codex-home ABSOLUTE_PATH` to choose another directory. It opens the native Codex login flow, checks readiness, and saves the new setting only after successful login. Active work finishes before the worker switches.

The private home has independent authentication, settings and history. Do not copy credential stores or share session or SQLite databases; duplicating rotating ChatGPT refresh tokens can invalidate one login. New threads can resume in the selected home; old threads in the previous home are not migrated. If a private home is already authenticated, select it without a new login with `strandock worker configure provider --provider codex --codex-home ABSOLUTE_PATH`. Set `--codex-home=""` on that configuration command to restore the inherited home. The worker's registration and model defaults are unchanged.

### 3. Connect your AI

**MCP.** Add `https://your-server.example/mcp` as a Streamable HTTP server. For ChatGPT, choose OAuth and run `docker compose exec strandock strandock admin mcp-code`. Enter the one-time code on the authorization screen. Other clients can connect with a bearer token and the permissions assigned to it.

> List my workers. Use the Linux server to check whether a service is healthy.

**CLI or HTTP.** Download the matching executable from [Releases](https://github.com/neuwcodebox/strandock/releases). Set `STRANDOCK_SERVER` to the public URL and `STRANDOCK_TOKEN` to the direct-execution token to try these commands.

```sh
strandock thread workers
strandock thread start --worker WORKER_ID --provider codex --prompt "Check the health of this server"
strandock thread wait --id THREAD_ID
strandock thread resume --id THREAD_ID --prompt "Investigate any problems you found"
```

Use the returned Thread ID to resume on the original worker and the Execution ID to track a particular request. Waiting stops when the execution finishes or requires attention; cancelling the wait does not stop the execution. Use `thread read` to inspect progress and event history.

To attach local files on start, repeat `--attach PATH` (or `--attach WORKSPACE_PATH=LOCAL_PATH`). To retrieve a file from an inactive thread, run `strandock thread request-file --id THREAD_ID --file result.txt`, then `strandock thread read-file --id ARTIFACT_ID --output result.txt` when it is ready. Add `--archive` to retrieve a directory as ZIP. Use `--file . --archive` for the entire workspace. MCP artifact results include an operator-authenticated download link. Large inputs use the CLI or HTTP binary upload API, with uploads split into requests of at most 16 MiB for reverse-proxy compatibility; MCP requests reference uploaded file IDs rather than carrying the bytes. Use `--help` for options and `--json` for automation. If a turn leaves background work running, check its status and end it before starting another execution on that thread.

## Operations

- **Access.** Agents run with the worker user's permissions. Give clients direct-execution credentials only when they may start work on their own, and use draft-only access when an operator must explicitly approve it. Review links identify the draft or provider request. Operators can sign in with a passkey registered under `/operator` using the administrator token, or use that token for a single review or recovery.
- **Notifications.** With `STRANDOCK_WEBHOOK_SECRET` set in the CLI environment, use `strandock admin hook --id default --url https://receiver.example/hook` to register a signed webhook. Read the thread to retrieve results and check delivery status.
- **Updates.** Set `STRANDOCK_VERSION` and run `docker compose pull && docker compose up -d`. Workers check signed releases and install an update at a safe point. Use `strandock worker configure worker` to change capacity and retention, and `strandock worker service restart` when a restart is needed.
- **Storage and backups.** Defaults are 32 concurrent executions, 20 GiB of workspace storage, and 30 days of inactive file retention. Uploaded input files are retained for 24 hours or while needed by pending work; retrieved artifacts are retained for 30 days. Back up the server volume while stopped and keep worker configuration, local state, workspaces, and native provider sessions. Threads stay on their original worker.

## Documentation

- [Requirements](docs/SPEC.md) · [Technical design](docs/TECH.md) · [Verification and next steps](docs/PLAN.md) (Korean)
- To build from source, run `go build -o strandock ./cmd/strandock`. The [development Compose overlay](compose.dev.yaml) builds the server locally.
