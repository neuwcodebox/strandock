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
| `STRANDOCK_ADMIN_TOKEN` | Enrollment, administration, and operator access. |
| `STRANDOCK_CLIENT_TOKEN` | Direct execution and inspection. |
| `STRANDOCK_DRAFT_TOKEN` | Draft creation and restricted inspection. |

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

To keep delegated conversations out of your normal Codex desktop history, give the worker its own Codex state directory. Use the worker's OS account to sign in to that directory first, then configure it:

**Linux**
```sh
private_home="$HOME/.config/strandock/codex"
mkdir -p "$private_home"
CODEX_HOME="$private_home" CODEX_SQLITE_HOME="$private_home" codex login
strandock worker configure provider --provider codex --codex-home "$private_home"
```

**Windows (new PowerShell session; close it when done)**
```powershell
$privateHome = Join-Path $env:APPDATA 'strandock\codex'
New-Item -ItemType Directory -Force $privateHome | Out-Null
$env:CODEX_HOME = $privateHome
$env:CODEX_SQLITE_HOME = $privateHome
codex login
strandock worker configure provider --provider codex --codex-home $privateHome
```

Use a fresh, dedicated directory; its Codex authentication, settings, and session history are independent. Do not copy credential stores or point the private home at your desktop's sessions or SQLite databases. The worker checks the new provider's readiness before switching and applies the configuration after active work finishes. New threads persist normally in the private home; old threads in the previous home are not migrated and cannot resume while the private home is selected. Use `--codex-home=""` to restore the inherited home. The worker's own identity and configuration do not change.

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
