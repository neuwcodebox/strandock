# Strandock

여러 PC와 서버에 설치된 AI 에이전트에 작업을 맡기고, 이후에도 같은 스레드에서 이어갈 수 있는 자체 호스팅 플랫폼입니다.

## 주요 기능

- Windows·Linux Worker 등록 및 연결 상태 조회
- Worker마다 여러 AI 에이전트(Codex, Claude Code)를 연결하고, 작업에 맞는 에이전트·모델·추론 레벨 선택
- MCP·HTTP API·CLI로 작업 시작, 진행 상황 조회, 추가 요청, 중단 및 재개
- 스레드마다 독립된 작업 공간과 파일 보존·정리
- 연결이 끊겨도 자동으로 재접속하고 실행 결과·질문·승인 요청을 이벤트로 전달
- Worker의 간편 설치, 자동 시작 및 서버 버전에 따른 자동 업데이트

## 서버 설치

[릴리스](https://github.com/neuwcodebox/strandock/releases)에 게시된 Docker 이미지 `ghcr.io/neuwcodebox/strandock`을 사용합니다. 별도 소스 코드나 개발 환경은 필요하지 않습니다.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

`.env`에 외부 HTTPS 주소와 인증 토큰을 설정합니다. 각 토큰은 `openssl rand -hex 32` 등으로 서로 다른 값을 생성합니다.

- `STRANDOCK_PUBLIC_URL`: Worker와 클라이언트가 접속할 서버 주소
- `STRANDOCK_ADMIN_TOKEN`: Worker 등록 관리 및 사용자 승인
- `STRANDOCK_CLIENT_TOKEN`: 작업 직접 실행 및 조회
- `STRANDOCK_DRAFT_TOKEN`: 실행할 작업의 초안 작성 및 조회

데이터는 Docker 볼륨에 저장되며 외부 접속에는 HTTPS 역방향 프록시가 필요합니다.

```sh
docker compose up -d

# Worker 일회용 등록 코드 발급 (15분 유효)
docker compose exec strandock strandock admin code
```

## Worker 설치

작업을 수행할 PC 또는 서버에서 Strandock 서버와 동일한 [릴리스 버전](https://github.com/neuwcodebox/strandock/releases)의 설치 명령을 실행합니다. 아래는 최신 릴리스 기준이며 이전 버전을 설치하려면 `latest/download` 대신 `download/v<버전>`을 사용합니다.

**Linux (amd64·arm64)**

```sh
installer=$(curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/install.sh) && sh -c "$installer" --
```

**Windows (amd64, PowerShell)**

```powershell
$installer = New-TemporaryFile; try { Invoke-WebRequest -UseBasicParsing 'https://github.com/neuwcodebox/strandock/releases/latest/download/install.ps1' -OutFile $installer.FullName -ErrorAction Stop; & ([scriptblock]::Create((Get-Content -LiteralPath $installer.FullName -Raw -Encoding UTF8))) } finally { Remove-Item -LiteralPath $installer.FullName -Force }
```

서버 주소, Worker 이름, 설명, 작업 폴더 경로(Enter로 기본값 선택)와 일회용 등록 코드를 입력하면 바이너리 다운로드 검증, 등록, 자동 시작 설정 및 진단이 이어집니다. Windows는 로그인 예약 작업, Linux는 systemd 사용자 서비스를 통해 실행됩니다. Linux에서 부팅 직후 실행하려면 해당 사용자의 linger를 활성화합니다.

### AI 에이전트 구성

각 Worker에는 사용할 AI 에이전트를 설치하고, Worker를 실행하는 사용자 계정에서 로그인합니다. Codex와 Claude Code를 동일한 Worker에 함께 구성해도 됩니다.

| AI 에이전트 | 설치 및 연결 |
| --- | --- |
| Codex | Codex CLI 설치 및 로그인. 기본 Provider로 등록되어 있습니다. |
| Claude Code | [Claude Code 연결 방법](providers/claude)에 따라 필요한 런타임 설치 및 Provider 등록. |

Codex는 App Server를 지원하는 CLI를 사용합니다. 현재 호환성 및 실제 계정 검증 범위는 [개발 계획 및 검증 현황](docs/PLAN.md)에서 확인할 수 있습니다.

```sh
strandock worker doctor
strandock worker service status
```

Provider 설정 변경은 진행 중인 작업이 끝나면 자동으로 반영됩니다. 필요하면 `strandock worker service restart`로 재시작을 요청할 수 있습니다. 터미널에서 직접 실행하려면 `strandock worker start`를 사용합니다.

## 작업 위임

직접 실행용 토큰을 `STRANDOCK_TOKEN`에, 서버 주소를 `STRANDOCK_SERVER` 환경 변수에 설정합니다.

```sh
# Worker, 사용 가능한 Provider와 모델 조회
strandock thread workers

# 원하는 Worker와 Provider에 새 작업 요청
strandock thread start --worker WORKER_ID --provider codex --prompt "저장소의 테스트를 확인해 줘"

# 진행 상황 및 결과 조회
strandock thread read --id THREAD_ID

# 이전 스레드에서 이어서 작업
strandock thread resume --id THREAD_ID --prompt "오류의 원인을 수정해 줘"
```

작업을 제출하면 스레드 ID와 실행 ID를 반환합니다. 이전 스레드를 재개할 때는 생성 당시의 Worker와 Provider를 그대로 사용합니다. 동일 Worker에 두 에이전트가 구성되어 있다면 `--provider codex` 또는 `--provider claude`로 선택합니다. 모델과 추론 레벨도 지정할 수 있으며 스레드마다 독립된 작업 공간을 사용합니다.

각 명령의 `--help`로 옵션과 예시를 확인하고, 자동화에서 JSON 응답이 필요할 때는 `--json`을 사용합니다. 요청한 산출물은 `thread read-file --id ARTIFACT_ID --output result.txt`로 저장할 수 있습니다.

### MCP 연결

MCP 클라이언트에 다음을 설정합니다.

- URL: `https://your-server.example/mcp`
- 전송 방식: Streamable HTTP
- 인증: Bearer 토큰 또는 OAuth(PKCE). ChatGPT에서는 OAuth를 선택하고 `strandock admin mcp-code`로 발급한 15분 유효 연결 코드를 인증 화면에서 한 번 사용합니다. OAuth 토큰은 MCP에만 사용되며 관리자 권한은 부여하지 않습니다.

직접 실행용 토큰으로는 즉시 작업을 위임할 수 있습니다. 초안 전용 토큰은 운영자가 확인할 검토 링크를 만들며, 승인된 작업만 실행합니다. 에이전트의 권한 요청과 질문은 검토 화면에서 내용을 확인하고 승인·거절 또는 답변할 수 있습니다. 복합 요청에는 검증된 JSON 입력을 사용합니다.

## 운영

- **서버 업데이트:** `.env`의 `STRANDOCK_VERSION`을 변경한 뒤 `docker compose pull && docker compose up -d`를 실행합니다. Worker는 고정된 서명 공개키와 체크섬을 검증하고 안전한 시점에 호환 버전으로 자동 갱신합니다.
- **Worker 설정:** 기본값은 동시 실행 32개, 작업 공간 20 GiB, 비활성 파일 보존 30일입니다. 등록 시 또는 `worker configure worker`로 변경하며 진행 중인 작업이 끝나면 자동 반영됩니다. 실행 중인 작업과 보존 대상으로 지정한 파일은 정리하지 않습니다.
- **알림:** `STRANDOCK_WEBHOOK_SECRET`을 설정한 운영자 CLI에서 `strandock admin hook --id default --url https://receiver.example/hook`으로 알림 대상을 등록합니다. 수신자는 이벤트 ID와 HMAC 서명·시각을 검증합니다.
- **백업:** 서버 중지 후 데이터 볼륨을 백업합니다. Worker는 설정, 로컬 DB, 작업 공간 및 Provider의 세션 데이터를 함께 보존합니다. 다른 머신으로의 자동 세션 이전은 지원하지 않습니다.
- **스레드 재개:** 실행이 끝나도 남아 있는 백그라운드 서비스는 별도로 표시됩니다. 잔여 실행을 종료한 뒤 기존 스레드를 재개할 수 있습니다.

## 문서

- [요구사항](docs/SPEC.md)
- [기술 설계](docs/TECH.md)
- [개발 계획 및 검증 현황](docs/PLAN.md)

## 개발

서버와 Worker는 Go로 구현합니다. Codex와 Claude Code의 공통 인터페이스 및 어댑터는 [`internal/provider`](internal/provider)에 있습니다. [`providers/claude`](providers/claude)는 Claude Agent SDK를 연결하는 Node.js 브리지입니다.

개발용 CLI는 `go build -o strandock ./cmd/strandock`으로 빌드합니다. 소스에서 서버를 실행하려면 `docker compose -f compose.yaml -f compose.dev.yaml up -d --build`를 사용합니다.

[릴리스 워크플로](.github/workflows/release.yml)는 서버 이미지와 서명된 Worker 바이너리, 설치 스크립트 및 Compose 예제를 게시합니다. 유지보수자는 최초 릴리스 전 `STRANDOCK_SIGNING_KEY`를 비밀로 구성하고 GHCR 패키지는 최초 게시 후 [공개 다운로드가 가능하도록 설정](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)합니다.
