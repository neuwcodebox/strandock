# Strandock

여러 PC와 서버의 AI 에이전트에 작업을 위임하고 지속적인 Thread를 관리하는 자체 호스팅 분산 실행 플랫폼입니다.

## 주요 기능

- Windows·Linux Worker 등록, Provider·모델·추론 레벨 선택
- MCP 및 HTTP API에서 Thread 시작·조회·재개·중단, 실행 중 질문과 사용자 승인
- Thread별 독립 작업 공간, 비동기 병렬 실행과 내구성 있는 이벤트·Webhook
- 간편한 설치 및 자동 시작, 서명된 Worker 릴리스의 호환 업데이트
- Codex App Server 및 선택적 Claude Agent SDK 어댑터

## 서버 설치

서버는 릴리스에 게시된 `ghcr.io/neuwcodebox/strandock` 이미지를 사용합니다. 소스 코드나 Go 개발 환경은 필요하지 않습니다. [릴리스](https://github.com/neuwcodebox/strandock/releases)에서 Compose와 환경 설정 예제를 내려받습니다.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

`.env`에 릴리스 버전과 실제 HTTPS 서버 주소, 서로 다른 충분히 긴 무작위 운영자·직접 실행·초안 토큰을 설정합니다(각각 `openssl rand -hex 32`로 생성). 비어 있거나 알려진 예시 문자열이면 서버가 기동하지 않습니다. 외부 접속은 HTTPS 역방향 프록시를 사용합니다. 서버의 데이터는 Docker 볼륨에 보존합니다.

```sh
docker compose up -d
# Worker 등록 코드 발급(15분 유효)
docker compose exec strandock strandock admin code
```

## Worker 설치

Worker를 실행할 OS 사용자로 Codex CLI를 설치하고 로그인합니다. 프로젝트 자동 신뢰 방지 기능(`disableImplicitProjectTrust`)이 있는 CLI가 필요하며 `0.181.0-alpha.18`에서 공식 스키마와 Thread 시작을 확인했습니다. [동일 버전의 릴리스](https://github.com/neuwcodebox/strandock/releases)에 게시된 설치 스크립트를 사용합니다. 아래 명령은 최신 릴리스용이며 특정 버전의 서버를 운영할 때는 `latest/download` 대신 `download/v<버전>` 경로를 사용합니다.

**Linux (amd64/arm64)**

```sh
installer=$(curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/install.sh) && sh -c "$installer" --
```

**Windows (amd64, PowerShell)**

```powershell
$installer = New-TemporaryFile; try { Invoke-WebRequest -UseBasicParsing 'https://github.com/neuwcodebox/strandock/releases/latest/download/install.ps1' -OutFile $installer.FullName -ErrorAction Stop; & ([scriptblock]::Create((Get-Content -LiteralPath $installer.FullName -Raw -Encoding UTF8))) } finally { Remove-Item -LiteralPath $installer.FullName -Force }
```

서버 주소, Worker 이름·설명, 일회용 등록 코드를 입력하면 다운로드 검증, 등록, 자동 시작 설정 및 진단이 이어집니다. 설치 스크립트는 신뢰하는 GitHub 릴리스에서 HTTPS로 내려받으며 해당 릴리스의 OS별 체크섬과 업데이트용 서명 공개키를 고정합니다. 기존 Worker는 설치 스크립트로 덮어쓰지 않고 자동 업데이트합니다.

```sh
strandock worker doctor
strandock worker service status
```

Windows는 로그인 기준 예약 작업, Linux는 systemd 사용자 서비스를 설치합니다. Linux 부팅 직후 시작이 필요한 경우 운영자가 해당 사용자의 linger를 활성화합니다. 서비스 대신 터미널에서 실행하려면 `strandock worker start`를 사용합니다.

## 사용 방법

직접 실행용 토큰을 `STRANDOCK_TOKEN`에, 서버 주소를 `STRANDOCK_SERVER` 환경 변수에 설정합니다.

```sh
strandock thread workers
strandock thread start --worker WORKER_ID --provider codex --prompt "저장소의 테스트를 확인해 줘" --persistent
strandock thread read --id THREAD_ID
strandock thread resume --id THREAD_ID --prompt "오류의 원인을 수정해 줘"
```

각 명령의 `--help`에서 옵션과 예시를 확인합니다. 스크립트에서 HTTP 응답이 필요한 경우 `--json`을 사용하고 요청한 파일은 `thread read-file --id ARTIFACT_ID --output result.txt`로 저장할 수 있습니다.

MCP를 사용하는 클라이언트에는 서버의 `/mcp` Streamable HTTP 주소 및 Bearer 인증 토큰을 설정합니다. 초안 전용 토큰은 실행 요청을 검토용으로 등록하고, 운영자가 검토 링크에서 토큰을 입력하고 요청 내용을 확인한 뒤 승인·실행합니다. Provider의 권한 승인과 질문은 Thread 상태의 검토 링크에서 명령·요청 범위를 확인하고 버튼이나 입력 폼으로 응답합니다. 복합 응답은 검증된 JSON 입력을 사용합니다. 작업 파일의 산출물 조회는 직접 실행 또는 운영자 권한에 한정됩니다.

Claude는 선택적 로컬 Provider입니다. [Claude 브리지](providers/claude)의 패키지 설치 후 해당 파일 경로를 Worker 설정에 등록할 수 있습니다. 실제 Claude Code 인증 및 SDK 버전별 기능 검증은 별도 환경에서 필요합니다.

## 운영

- 서버를 갱신할 때 `.env`의 `STRANDOCK_VERSION`을 새 릴리스 버전으로 변경하고 `docker compose pull && docker compose up -d`로 배포합니다. Worker는 안전한 시점에 서버가 제공하는 서명된 호환 릴리스로 자동 갱신합니다.
- 기본 Worker 실행 슬롯은 32, 작업 공간 한도는 20 GiB, 비활성 파일 보존은 30일입니다. 등록 또는 `worker configure worker`로 설정하고 Worker를 재시작하여 적용합니다. 실행 중인 작업이나 고정된 파일은 정리하지 않습니다.
- 운영자 토큰으로 `admin hook --id default --url https://receiver.example/hook`을 호출해 기본 통지 대상을 설정할 수 있습니다. 서명 키는 `STRANDOCK_WEBHOOK_SECRET` 환경 변수로 전달합니다. 수신자는 이벤트 ID와 HMAC 서명/시각을 확인합니다.
- 서버 백업은 서버 중지 후 Docker 데이터 볼륨 전체를 백업합니다. Worker도 중지 후 설정·로컬 DB·작업 공간과 원래 Provider의 세션 데이터는 함께 보존합니다. 다른 머신으로의 세션 자동 이전은 지원하지 않습니다.
- 계속 실행되는 서비스가 남아 있는 Thread는 작업 완료와 배경 실행 상태가 별개이며, 남은 실행을 명시적으로 종료한 뒤 재개합니다.

## 검증 및 문서

- [요구사항](docs/SPEC.md)
- [기술 설계](docs/TECH.md)
- [개발 계획 및 검증 현황](docs/PLAN.md)

## 개발

개발용 CLI는 `go build -o strandock ./cmd/strandock`으로 생성합니다. 소스에서 실행하는 변경 검증에는 `docker compose -f compose.yaml -f compose.dev.yaml up -d --build`를 사용합니다. 공식 배포 이미지는 [릴리스 워크플로](.github/workflows/release.yml)가 서명 키로 Worker 아티팩트 및 설치 파일을 생성하고 함께 게시합니다. 처음 릴리스를 게시하기 전에는 `STRANDOCK_SIGNING_KEY`를 유지보수용 비밀로 구성하고, GHCR 패키지는 첫 게시 후 [공개 다운로드가 가능하도록 설정](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)합니다. 실제 릴리스가 없는 개발 버전은 공개 이미지·설치 파일을 사용할 수 없습니다.
