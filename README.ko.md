# Strandock

[English](README.md) · [한국어](README.ko.md) · [릴리스](https://github.com/neuwcodebox/strandock/releases)

![Strandock으로 AI 클라이언트와 여러 Windows·Linux 워커를 연결하고 에이전트·모델·추론 레벨을 선택해 스레드를 실행·재개하고 결과와 이벤트를 확인하는 흐름.](docs/assets/strandock-overview.svg)

**내 AI가 내가 가진 컴퓨터에서 직접 일하게 하세요.**

Strandock은 AI 비서나 자동화 도구가 여러 PC와 서버에서 실행 중인 AI 에이전트에게 작업을 맡길 수 있는 자체 호스팅 플랫폼입니다. 컴퓨터를 한 번 연결해 두면 작업마다 적절한 워커를 선택하고, 필요할 때 기존 스레드에서 이어서 진행할 수 있습니다.

ChatGPT 같은 MCP 클라이언트뿐만 아니라 HTTP API와 CLI에서도 사용할 수 있습니다. 실제 작업은 선택한 컴퓨터에 설치된 에이전트와 도구, 그 컴퓨터에 설정된 AI 계정을 활용하여 실행됩니다.

## 어떻게 활용할 수 있나요?

- ChatGPT에게 Linux 서버에서 운영 중인 서비스의 상태를 점검하고 정리해 달라고 요청합니다.
- 외출 중에 Windows 워크스테이션에 빌드나 GPU가 필요한 작업을 맡깁니다.
- 별도 컴퓨터에 시간이 오래 걸리는 데이터 처리 작업을 맡기고, 나중에 결과를 바탕으로 이어서 요청합니다.

원격 터미널을 직접 열거나 작업이 끝날 때까지 클라이언트를 연결해 둘 필요가 없습니다.

## 동작 방식

1. **컴퓨터 연결:** 각 PC와 서버에서 Strandock 워커를 실행합니다. 중앙 서버에 워커의 이름과 기능, AI 에이전트 및 사용 가능한 모델이 등록됩니다.
2. **스레드 실행:** AI가 등록된 워커를 조회하고 원하는 컴퓨터와 에이전트에 작업을 전달합니다. Strandock은 전용 작업 공간을 만들어 해당 에이전트의 세션을 시작합니다.
3. **결과 확인:** 진행 상황과 이벤트를 확인하고, 필요한 질문에 답하거나 산출물을 가져옵니다. 나중에 같은 스레드를 재개하여 기존 작업을 이어갈 수 있습니다.

Strandock은 실행과 연결을 관리하는 플랫폼으로, AI 모델이나 코딩 에이전트 자체를 대체하지 않습니다. 특정 저장소나 개발 워크플로에도 종속되지 않습니다.

## 주요 기능

- **내 컴퓨터 활용:** Windows(x64)와 Linux(x64/ARM64) 지원, 연결이 끊기면 자동 재연결
- **에이전트 선택:** Codex App Server와 Claude Agent SDK 어댑터, 워커별 복수 에이전트 등록 및 지원 모델·추론 레벨 선택
- **지속되는 스레드:** 동일한 API로 작업 시작, 조회, 추가 지시, 중단 및 재개, 스레드별 독립 작업 공간과 파일 보존 정책
- **백그라운드 실행:** 비동기 작업 제출 및 결과 확인, 질문·승인 요청·실패·결과를 이벤트로 전달하고 서명된 웹훅으로 알림 지원
- **간편한 운영:** Docker 서버 이미지, 워커 설치 스크립트와 자동 시작, 서명 검증을 통한 자동 업데이트
- **다양한 연결 방식:** OAuth 또는 Bearer 토큰 기반 Streamable HTTP MCP, HTTP API와 CLI, 직접 실행과 초안 전용 권한 분리

## 시작하기

### 1. 서버 배포

공개된 Docker 이미지를 사용합니다. 저장소를 클론하거나 소스 코드를 빌드할 필요는 없습니다.

```sh
curl -fsSLO https://github.com/neuwcodebox/strandock/releases/latest/download/compose.yaml
curl -fsSL https://github.com/neuwcodebox/strandock/releases/latest/download/strandock.env.example -o .env
```

실행하기 전에 `.env`를 수정합니다.

| 환경 변수 | 용도 |
| --- | --- |
| `STRANDOCK_PUBLIC_URL` | 워커, 클라이언트, 운영자 패스키가 사용하는 외부 HTTPS 주소 |
| `STRANDOCK_ADMIN_TOKEN` | 워커 등록, CLI 관리, 운영자 패스키 등록 및 복구 |
| `STRANDOCK_CLIENT_TOKEN` | 스레드 직접 실행 및 조회 |
| `STRANDOCK_DRAFT_TOKEN` | 실행 권한 없이 초안 작성 및 조회 |

각 토큰은 `openssl rand -hex 32` 등의 방법으로 서로 다른 안전한 임의 값을 생성합니다. Compose 파일은 서버를 localhost에 바인딩하므로 외부 접속을 위해 HTTPS 역방향 프록시를 설정합니다. 서버 데이터는 Docker 볼륨에 보존됩니다.

```sh
docker compose up -d
docker compose exec strandock strandock admin code
```

마지막 명령은 15분 동안 유효한 워커 일회용 등록 코드를 발급합니다.

### 2. 워커 등록

작업을 수행할 컴퓨터에서 서버와 동일한 [릴리스](https://github.com/neuwcodebox/strandock/releases)의 설치 스크립트를 실행합니다. 아래는 최신 릴리스 기준이며 버전을 고정하려면 `latest/download`를 `download/v<버전>`으로 바꿉니다.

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

서버 주소, 워커 이름과 설명, 작업 공간 루트(Enter로 기본값 선택), 등록 코드를 입력합니다. 설치 스크립트가 바이너리 검증, 워커 등록, 자동 시작 설정 및 진단을 진행합니다.

Windows는 로그인 예약 작업, Linux는 systemd 사용자 서비스로 실행합니다. Linux에서 사용자 로그인 없이 부팅 시 자동 시작하려면 linger를 활성화합니다.

사용할 AI 에이전트를 설치하고 워커를 실행하는 OS 사용자 계정에서 인증합니다.

| 에이전트 | 구성 방법 |
| --- | --- |
| Codex | App Server를 지원하는 Codex CLI 설치 및 로그인. 기본으로 등록됩니다. |
| Claude Code | [Claude Agent SDK 브리지](providers/claude) 설치 및 등록 |

한 워커에 두 에이전트를 함께 등록할 수 있습니다. 에이전트별 지원 기능과 실제 검증 범위는 [개발 및 검증 현황](docs/PLAN.md)을 참고하세요.

```sh
strandock worker doctor
strandock worker service status
```

### 3. AI 연결

**MCP (AI 비서에 권장)**

원격 MCP를 지원하는 클라이언트에 서버를 추가합니다.

- URL: `https://your-server.example/mcp`
- 전송 방식: Streamable HTTP
- 인증: OAuth(PKCE) 또는 Bearer 토큰

ChatGPT에서는 OAuth를 선택합니다. 서버에서 `strandock admin mcp-code`로 단기 연결 코드를 발급하여 인증 화면에 한 번 입력하면 됩니다. 발급된 인증 정보는 MCP 범위에 한정되며 서버 관리자 권한은 부여하지 않습니다.

연결이 완료되었으면 AI에게 다음처럼 요청해 보세요.

> 등록된 워커를 확인하고, Linux 서버에서 운영 중인 서비스의 상태를 점검해 줘.

별도의 대화 UI는 필요하지 않습니다.

**CLI / HTTP**

[릴리스](https://github.com/neuwcodebox/strandock/releases)에서 운영체제에 맞는 Strandock 실행 파일을 다운로드합니다. `STRANDOCK_SERVER`에 서버 주소, `STRANDOCK_TOKEN`에 직접 실행용 토큰을 설정합니다.

```sh
# 워커와 사용 가능한 에이전트·모델 조회
strandock thread workers

# 스레드 시작
strandock thread start --worker WORKER_ID --provider codex --prompt "서버 상태를 점검해 줘"

# 진행 상황과 결과 조회
strandock thread read --id THREAD_ID

# 같은 스레드에서 이어서 작업
strandock thread resume --id THREAD_ID --prompt "발견한 문제들의 원인을 조사해 줘"
```

스레드 생성 시 스레드 ID와 실행 ID를 반환합니다. 재개할 때는 생성 당시의 워커와 에이전트를 그대로 사용합니다. 명령별 옵션은 `--help`, 자동화용 응답은 `--json`, 요청한 산출물 다운로드는 `strandock thread read-file --id ARTIFACT_ID --output result.txt`를 사용합니다. HTTP API는 [기술 설계](docs/TECH.md)를 참고하세요.

### 초안 및 에이전트 요청 검토

1. 검토 링크에서 **Manage operator access**를 선택하거나 설정한 공개 URL의 `/operator`를 엽니다. 관리자 토큰과 기기 이름을 입력하고 **Register passkey**를 선택합니다. Windows Hello 또는 휴대전화의 지문, 얼굴 인식, PIN 안내를 따릅니다.
2. 원래 검토 링크를 엽니다. 로그인된 브라우저에서는 초안이나 에이전트 요청이 바로 표시됩니다. 세션이 없으면 **Sign in with a passkey**로 로그인한 뒤 같은 검토 화면으로 돌아갑니다. 링크는 검토할 대상을 식별하는 데만 사용됩니다.
3. 초안 내용, 리비전, 만료 시각을 확인한 뒤 **Approve and execute**를 누릅니다. 에이전트의 질문이나 권한 요청에는 각각 답변 또는 결정을 제출합니다. 브라우저 세션은 30분간 사용하지 않거나 로그인 후 12시간이 지나면 만료됩니다. 이미 제출한 작업은 계속됩니다.

다른 기기를 추가할 때는 해당 기기에서 같은 운영자 페이지를 열고 관리자 토큰으로 이름이 붙은 패스키를 등록합니다. 기기의 자격 증명 관리자가 동기화한 패스키도 사용할 수 있습니다. **Sign out**을 누르면 현재 브라우저에서 로그아웃합니다. 기기를 잃어버렸다면 다른 기기로 로그인한 뒤 토큰으로 분실한 패스키를 삭제합니다. 다른 패스키가 없으면 토큰으로 패스키를 모두 삭제하고 다시 등록할 수 있습니다. 복구 동작은 모든 브라우저 세션을 종료합니다. 각 검토 페이지의 토큰 인증과 CLI의 관리자 토큰 인증도 사용할 수 있습니다.

브라우저에서는 `STRANDOCK_PUBLIC_URL`에 지정한 HTTPS 도메인, 포트, 경로 접두사를 그대로 사용하세요. 역방향 프록시에서 TLS를 종료하고, 설정한 경로 접두사를 제거한 뒤 Strandock으로 전달합니다. 공개 오리진이 바뀌면 새 주소에서 패스키를 다시 등록해야 합니다.

## 운영

- **업데이트:** `.env`의 `STRANDOCK_VERSION`을 원하는 릴리스로 변경한 뒤 `docker compose pull && docker compose up -d`를 실행합니다. 워커는 업데이트 매니페스트 서명과 체크섬을 검증하고 적절한 시점에 갱신합니다.
- **워커 설정:** 기본값은 동시 실행 32개, 작업 공간 20 GiB, 비활성 파일 보존 30일입니다. 워커 설정은 `strandock worker configure worker`로 변경하며 에이전트 설정은 실행 중인 작업이 끝나면 반영됩니다. 필요할 때 `strandock worker service restart`를 사용합니다.
- **이벤트:** `STRANDOCK_WEBHOOK_SECRET`을 설정한 후 `strandock admin hook --id default --url https://receiver.example/hook`으로 서명된 웹훅 알림을 등록합니다. 수신자는 이벤트 ID, 시각, HMAC 서명을 검증합니다.
- **신뢰와 권한:** 워커의 에이전트는 해당 OS 사용자의 권한으로 실행됩니다. 직접 실행용 인증 정보는 비공개로 관리하고, 운영자 승인이 필요한 경우 초안 전용 권한을 사용합니다. HTTPS와 신뢰할 수 있는 컴퓨터의 에이전트 계정 설정을 사용하세요.
- **보존과 백업:** 실행 중이거나 보존 대상으로 지정한 작업 공간은 정리하지 않습니다. 서버 중지 후 데이터 볼륨을 백업하고, 워커 설정·로컬 상태·작업 공간·에이전트 세션 데이터도 보존합니다. 스레드를 다른 컴퓨터로 자동 이동하는 기능은 지원하지 않습니다.

AI의 턴이 끝나더라도 백그라운드 작업이 남아 있다면 별도로 표시합니다. 잔여 실행이 종료된 뒤 기존 스레드를 재개할 수 있습니다.

## 문서

- [요구사항](docs/SPEC.md)
- [기술 설계](docs/TECH.md)
- [개발 및 검증 현황](docs/PLAN.md)

## 개발

서버와 워커는 Go로 작성되었습니다. 에이전트의 공통 인터페이스와 어댑터는 [`internal/provider`](internal/provider)에 있으며, [Claude 브리지](providers/claude)는 공식 Node.js Agent SDK를 사용합니다.

```sh
go build -o strandock ./cmd/strandock
go test ./...
docker compose -f compose.yaml -f compose.dev.yaml up -d --build
```

운영자 브라우저 테스트는 격리된 HTTPS 역방향 프록시와 Chromium 가상 인증기를 사용합니다. `python -m pip install playwright==1.66.1` 및 `python -m playwright install chromium`으로 준비한 뒤 `STRANDOCK_TEST_CHROMIUM=1 go test ./internal/server -run TestOperatorPasskeyChromium -count=1`을 실행합니다. PowerShell에서는 Go 명령 전에 `$env:STRANDOCK_TEST_CHROMIUM = '1'`을 설정합니다.

[릴리스 워크플로](.github/workflows/release.yml)는 멀티 아키텍처 서버 이미지, 서명된 워커, 설치 스크립트와 Compose 예제를 게시합니다. 유지보수자는 게시 전에 `STRANDOCK_SIGNING_KEY`를 설정하고 [GHCR 패키지의 공개 다운로드](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)를 활성화합니다.
