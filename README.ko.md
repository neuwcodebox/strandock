# Strandock

[English](README.md) · [한국어](README.ko.md) · [릴리스](https://github.com/neuwcodebox/strandock/releases)

![AI 클라이언트가 Strandock을 통해 Windows와 Linux 워커에 작업을 맡기고 결과를 받는 구성.](docs/assets/strandock-overview.svg)

Strandock은 AI 비서나 스크립트에서 내 PC와 서버의 에이전트에 작업을 맡길 수 있는 자체 호스팅 서비스입니다. 워커와 에이전트를 골라 요청을 제출하고 나중에 결과를 확인할 수 있습니다. 스레드마다 작업 공간이 있고 처음 선택한 워커에서 이어서 작업합니다. 클라이언트 연결을 끊어도 작업은 계속됩니다.

- ChatGPT에 Linux 서버의 서비스 상태를 확인해 달라고 요청합니다.
- 자리를 비운 동안 Windows 워크스테이션에 빌드나 GPU가 필요한 작업을 맡깁니다.
- 오래 걸리는 데이터 처리 작업을 다른 머신에 맡기고 같은 스레드에서 후속 작업을 요청합니다.

## 시작하기

### 1. 서버 배포

[릴리스](https://github.com/neuwcodebox/strandock/releases)의 Compose 파일과 환경 설정 예제를 받습니다. 서버는 게시된 Docker 이미지를 사용하고 상태는 볼륨에 저장합니다.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

| `.env` 설정 | 용도 |
| --- | --- |
| `STRANDOCK_VERSION` | 서버 이미지 태그. 워커 설치에도 같은 릴리스를 사용합니다. |
| `STRANDOCK_PUBLIC_URL` | 워커와 클라이언트가 사용하는 외부 HTTPS 주소. |
| `STRANDOCK_CODEX_PERMISSIONS` | 전체 Codex 워커 공통 권한: `native`(기본값) 또는 `approve-for-me`. |
| `STRANDOCK_ADMIN_TOKEN` | 워커 등록, 관리 명령, 운영자 접근. |
| `STRANDOCK_CLIENT_TOKEN` | 직접 실행과 조회. |
| `STRANDOCK_DRAFT_TOKEN` | 초안 생성과 제한된 조회. |

`approve-for-me`를 선택하면 Codex 공식 App Server의 시작·재개 요청에 `approval_policy = "on-request"`, `approvals_reviewer = "auto_review"`, `sandbox_mode = "workspace-write"`를 적용합니다. 서버에서 한 번 설정하거나 `strandock server --codex-permissions approve-for-me`로 선택하며 워커 재로그인, 개별 설정 파일 편집은 필요 없습니다. 접수된 실행은 재시도·복구에서도 선택된 정책을 유지하고, 이미 실행 중인 작업은 변경하지 않습니다. 이전 버전 워커는 업데이트가 필요하며 자동 심사 대상이 아닌 권한 요청은 기존처럼 운영자에게 전달합니다. 다른 Provider와 일반 Codex 설정은 변경하지 않습니다. Windows 네이티브 샌드박스가 미설정인 경우에만 관리 실행의 `windows.sandbox = "unelevated"`를 지정하여 `workspace-write`가 읽기 전용으로 제한되는 것을 방지하고, 기존 백엔드 선택은 유지합니다.

`openssl rand -hex 32`를 각각 실행하는 등 서로 다른 무작위 값 세 개를 생성합니다. Compose는 서버를 루프백에 바인딩합니다. 앞단에 HTTPS 역방향 프록시를 두고 `STRANDOCK_PUBLIC_URL`에 정확한 외부 주소를 설정합니다. 주소에 경로 접두사가 있으면 프록시에서 제거한 뒤 전달합니다.

```sh
docker compose up -d
docker compose exec strandock strandock admin code
```

등록 코드는 15분 동안 한 번 사용할 수 있습니다.

### 2. 워커 등록

에이전트를 실행할 머신에서 서버 릴리스에 해당하는 설치 파일을 사용합니다. 아래 예시는 최신 릴리스를 사용합니다. 버전을 고정하려면 `latest/download`를 `download/v<version>`으로 바꿉니다.

**Linux (amd64 또는 arm64)**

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

서버 주소, 워커 이름과 설명, 작업 공간 루트 또는 기본값, 등록 코드를 입력합니다. 설치 파일은 실행 파일을 검증하고 워커를 등록한 뒤 자동 시작 설정과 진단을 수행합니다. Windows에서는 사용자 로그인 시 시작합니다. Linux는 systemd 사용자 서비스를 사용하며 로그인 없이 부팅 시 시작하려면 linger를 활성화합니다.

워커를 실행하는 OS 계정에서 사용할 에이전트를 설치하고 로그인합니다. Codex는 App Server를 지원하는 Codex CLI를 사용하며 기본으로 설정됩니다. Claude Code는 선택 사항인 [Claude Agent SDK 브리지](providers/claude/README.md)를 설정합니다. 한 워커에서 두 에이전트를 사용할 수 있습니다. 모델·추론 설정과 제어 기능은 에이전트별로 다릅니다.

```sh
strandock worker doctor
strandock worker service status
```

#### Codex 대화 기록 분리 (선택)

일반 Codex 대화 목록과 위임 작업을 분리하려면 등록된 워커의 OS 계정에서 다음 명령을 실행합니다.

```sh
strandock worker login
```

브라우저가 없는 워커는 ChatGPT 계정의 디바이스 코드 인증을 활성화한 뒤 `strandock worker login --device-auth`를 사용합니다. 기존 전용 디렉터리가 설정되어 있으면 그 위치를 사용하고, 아니면 워커 데이터 디렉터리의 `codex`를 사용합니다. 기본 경로는 Windows의 `%APPDATA%\strandock\codex`, Linux의 `~/.config/strandock/codex`이며 `--codex-home ABSOLUTE_PATH`로 달리 지정할 수 있습니다. 네이티브 Codex 로그인과 준비 상태 확인에 성공한 뒤에만 설정을 저장하며 진행 중인 작업이 끝나면 적용합니다.

전용 디렉터리의 인증·설정·대화 이력은 독립적입니다. 회전하는 ChatGPT 인증 토큰의 복제는 한쪽 로그인을 무효화할 수 있으므로 기존 인증 저장소를 복사하거나 세션 및 SQLite DB를 공유하지 않습니다. 새 스레드는 재개할 수 있지만 이전 저장소의 세션은 자동 이관하지 않습니다. 이미 인증된 디렉터리를 새 로그인 없이 선택하려면 `strandock worker configure provider --provider codex --codex-home ABSOLUTE_PATH`를, 기본 동작을 복원하려면 구성 명령에 `--codex-home=""`을 사용합니다. 워커 등록 정보와 기본 모델 설정은 유지됩니다.

### 3. AI 연결

**MCP.** `https://your-server.example/mcp`를 Streamable HTTP 서버로 추가합니다. ChatGPT에서는 OAuth를 선택하고 `docker compose exec strandock strandock admin mcp-code`를 실행합니다. 인증 화면에 일회용 코드를 입력합니다. 다른 클라이언트는 부여받은 권한의 Bearer 토큰으로 연결할 수 있습니다.

> 등록된 워커를 보여 줘. Linux 서버에서 서비스가 정상인지 확인해 줘.

**CLI 또는 HTTP.** [릴리스](https://github.com/neuwcodebox/strandock/releases)에서 실행 파일을 받습니다. 아래 명령을 사용하려면 `STRANDOCK_SERVER`에 외부 주소를, `STRANDOCK_TOKEN`에 직접 실행용 토큰을 설정합니다.

```sh
strandock thread workers
strandock thread start --worker WORKER_ID --provider codex --prompt "이 서버의 상태를 점검해 줘"
strandock thread wait --id THREAD_ID
strandock thread resume --id THREAD_ID --prompt "발견한 문제의 원인을 조사해 줘"
```

반환된 스레드 ID로 처음 선택한 워커에서 이어서 작업하고, 실행 ID로 개별 요청을 추적합니다. 대기는 실행이 끝나거나 사용자 조치가 필요하면 반환되며, 대기만 취소해도 실제 작업은 계속됩니다. 진행과 이벤트 이력은 `thread read`로 조회합니다.

시작할 때 로컬 파일은 `--attach PATH` (또는 `--attach WORKSPACE_PATH=LOCAL_PATH`)를 반복해 첨부합니다. 비활성 스레드의 파일은 `strandock thread request-file --id THREAD_ID --file result.txt`로 요청하고 준비되면 `strandock thread read-file --id ARTIFACT_ID --output result.txt`로 받습니다. 디렉터리는 `--archive`, 작업 공간 전체는 `--file . --archive`로 ZIP 파일을 요청합니다. MCP 산출물 조회는 운영자 인증이 필요한 다운로드 링크를 반환합니다. 대용량 입력은 CLI 또는 HTTP 바이너리 업로드 API로 전송합니다. 프록시 호환을 위해 업로드 요청은 최대 16 MiB씩 나누고, MCP 요청에서는 업로드 ID를 참조합니다. 옵션은 `--help`, 자동화에는 `--json`을 사용합니다. 턴이 끝난 뒤 백그라운드 작업이 남아 있으면 상태를 확인하고 종료한 다음 같은 스레드에서 새 실행을 시작합니다.

## 운영

- **접근 권한.** 에이전트는 워커 사용자 계정의 권한으로 실행됩니다. 스스로 작업을 시작해도 되는 클라이언트에만 직접 실행 권한을 부여하고, 운영자의 명시적 승인이 필요하면 초안 전용 권한을 사용합니다. 검토 링크는 초안이나 에이전트 요청을 식별합니다. 운영자는 관리자 토큰으로 `/operator`에서 패스키를 등록해 로그인하거나, 토큰으로 개별 요청을 검토하고 접근을 복구할 수 있습니다.
- **알림.** CLI 환경에 `STRANDOCK_WEBHOOK_SECRET`을 설정하고 `strandock admin hook --id default --url https://receiver.example/hook`으로 서명된 웹훅을 등록합니다. 스레드를 조회하면 결과와 알림 전달 상태를 확인할 수 있습니다.
- **업데이트.** `STRANDOCK_VERSION`을 지정하고 `docker compose pull && docker compose up -d`를 실행합니다. 워커는 릴리스 서명을 확인하고 안전한 시점에 갱신합니다. 용량과 보존 설정은 `strandock worker configure worker`로 변경하고, 재시작이 필요하면 `strandock worker service restart`를 사용합니다.
- **저장과 백업.** 기본값은 동시 실행 32개, 작업 공간 20 GiB, 비활성 파일 보존 30일입니다. 업로드된 입력은 24시간 또는 활성 작업이 필요한 동안, 회수한 산출물은 30일간 보존합니다. 서버를 중지한 상태에서 볼륨을 백업하고 워커 설정, 로컬 상태, 작업 공간과 에이전트 세션도 보존합니다. 스레드는 처음 선택한 워커에 남습니다.

## 문서

- [요구사항](docs/SPEC.md) · [기술 설계](docs/TECH.md) · [검증과 다음 작업](docs/PLAN.md)
- 소스에서 빌드하려면 `go build -o strandock ./cmd/strandock`을 실행합니다. [개발용 Compose 오버레이](compose.dev.yaml)는 서버를 로컬에서 빌드합니다.
