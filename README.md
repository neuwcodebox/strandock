# Strandock

여러 PC와 서버의 AI 에이전트에 작업을 위임하고 지속적인 Thread를 관리하는 자체 호스팅 분산 실행 플랫폼입니다.

## 주요 기능

- Windows·Linux Worker 등록, Provider·모델·추론 레벨 선택
- MCP 및 HTTP API에서 Thread 시작·조회·재개·중단, 실행 중 질문과 사용자 승인
- Thread별 독립 작업 공간, 비동기 병렬 실행과 내구성 있는 이벤트·Webhook
- 간편한 설치 및 자동 시작, 서명된 Worker 릴리스의 호환 업데이트
- Codex App Server 및 선택적 Claude Agent SDK 어댑터

## 시작하기

서버의 설정과 DB는 Docker 볼륨에 보존합니다. 먼저 `.env.example`을 `.env`로 복사하고 세 개의 서로 다른 충분히 긴 무작위 토큰을 설정합니다(각각 `openssl rand -hex 32`로 생성). 비어 있거나 기존 예시 문자열을 사용하면 서버가 기동하지 않습니다. 외부 접속 시 HTTPS 역방향 프록시를 사용하고 `STRANDOCK_PUBLIC_URL`을 실제 HTTPS 주소로 설정합니다.

```sh
docker compose up -d --build
```

서버와 같은 머신 또는 관리 PC에서 Go 1.27로 CLI를 빌드할 수 있습니다.

```sh
go build -o strandock ./cmd/strandock
```

운영자 토큰을 `STRANDOCK_ADMIN_TOKEN` 환경 변수로 설정한 뒤 일회용 Worker 등록 코드를 발급합니다. 코드는 15분간 유효합니다.

```sh
./strandock admin code --server https://your-server.example
```

Worker에서 프로젝트 자동 신뢰 방지 기능(`disableImplicitProjectTrust`)을 지원하는 Codex CLI를 설치하고 해당 OS 사용자로 로그인한 뒤 실행합니다. `0.181.0-alpha.18`에서 공식 스키마와 Thread 시작을 확인했습니다. 지원 여부는 `worker doctor`에서 표시하며, 해당 기능이 없는 구버전에서는 작업을 실행하지 않습니다. Windows의 경우 빌드 파일 이름은 `strandock.exe`입니다.

```sh
./strandock worker register --server https://your-server.example --name home-pc --description "개발 PC"
./strandock worker doctor
./strandock worker service install
```

서비스 대신 터미널에서 실행하려면 `strandock worker start`를 사용합니다. Linux 사용자 서비스가 부팅 직후 시작하려면 운영자 환경에 맞춰 systemd 사용자 서비스 및 linger를 구성합니다. Windows는 로그인 기준 예약 작업을 설치합니다.

릴리스 바이너리는 신뢰할 수 있는 경로에서 다운로드한 SHA-256 값을 이용해 [Linux 설치 스크립트](scripts/install.sh)나 [Windows PowerShell 설치 스크립트](scripts/install.ps1)로 설치·등록할 수 있습니다. 자동 업데이트를 사용하려면 등록할 때 신뢰할 수 있는 경로로 받은 서명 공개키를 `--release-key`로 지정합니다. [릴리스 워크플로](.github/workflows/release.yml)는 서명 키를 설정한 태그 릴리스에서 Worker 바이너리와 서버 이미지를 함께 게시하도록 구성했습니다.

## 사용 방법

직접 실행용 토큰을 `STRANDOCK_TOKEN`에, 서버 주소를 `STRANDOCK_SERVER` 환경 변수에 설정합니다.

```sh
strandock thread workers
strandock thread start --worker WORKER_ID --provider codex --prompt "저장소의 테스트를 확인해 줘" --persistent
strandock thread read --id THREAD_ID
strandock thread resume --id THREAD_ID --prompt "오류의 원인을 수정해 줘"
```

MCP를 사용하는 클라이언트에는 서버의 `/mcp` Streamable HTTP 주소 및 Bearer 인증 토큰을 설정합니다. 초안 전용 토큰은 실행 요청을 검토용으로 등록하고, 운영자가 인증된 검토 페이지에서 직접 실행합니다. 승인 및 질문은 Thread 상태에서 조회하며, 작업 파일의 산출물 조회는 직접 실행 또는 운영자 권한에 한정됩니다.

Claude는 선택적 로컬 Provider입니다. [Claude 브리지](providers/claude)의 패키지 설치 후 해당 파일 경로를 Worker 설정에 등록할 수 있습니다. 실제 Claude Code 인증 및 SDK 버전별 기능 검증은 별도 환경에서 필요합니다.

## 운영

- 기본 Worker 실행 슬롯은 32, 작업 공간 한도는 20 GiB, 비활성 파일 보존은 30일입니다. 등록 또는 `worker configure worker`로 설정하고 Worker를 재시작하여 적용합니다. 실행 중인 작업이나 고정된 파일은 정리하지 않습니다.
- 운영자 토큰으로 `admin hook --id default --url https://receiver.example/hook`을 호출해 기본 통지 대상을 설정할 수 있습니다. 서명 키는 `STRANDOCK_WEBHOOK_SECRET` 환경 변수로 전달합니다. 수신자는 이벤트 ID와 HMAC 서명/시각을 확인합니다.
- 서버 백업은 서버 중지 후 Docker 데이터 볼륨 전체를 백업합니다. Worker도 중지 후 설정·로컬 DB·작업 공간과 원래 Provider의 세션 데이터는 함께 보존합니다. 다른 머신으로의 세션 자동 이전은 지원하지 않습니다.
- 계속 실행되는 서비스가 남아 있는 Thread는 작업 완료와 배경 실행 상태가 별개이며, 남은 실행을 명시적으로 종료한 뒤 재개합니다.

## 검증 및 문서

- [요구사항](docs/SPEC.md)
- [기술 설계](docs/TECH.md)
- [개발 계획 및 검증 현황](docs/PLAN.md)
