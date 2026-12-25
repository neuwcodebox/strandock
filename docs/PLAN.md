# Strandock — 개발 계획

## 현재 상태

<!-- 진행 단계, 목표 일정·가용 시간, 장애와 남은 확인 사항을 간결하게 유지한다. 구현 상태와 검증 범위를 구분해 어디까지 확인했는지 밝힌다. -->

- **현재 단계:** v0.1.5 첫 실사용 성공 및 v0.1.6 수정 릴리스 운영 반영(2026-12-25). P6의 기본 종단 간 흐름을 확인했으며, 운영 신뢰성 및 예외 흐름 검증을 이어간다.
- **실환경 확인:** 운영 Server에 Windows amd64/Linux arm64 Worker가 등록·연결되어 있고 v0.1.5에서 v0.1.6으로 자동 갱신됐다. 인증된 Codex CLI 0.180.0(안정 버전)에서 실제 작업이 완료됐다. ChatGPT의 OAuth MCP 연결을 통해 Worker 탐색, 작업 시작·결과 조회·재개, 작업 폴더의 파일 유지, Linux Kubernetes 서비스 현황 조사까지 확인했다. 추가 검증에서 양 플랫폼의 명시 첨부·산출물 회수(바이트 비교), 동시 실행, 동일 요청 ID 중복 실행 방지, 실행 중 steer/interrupt, 모델·effort 변경 후 재개, 짧은 persistent goal 및 유한 background 감독·중단을 확인했다. v0.1.6에서 보존된 초안을 실제 운영자가 브라우저로 승인하고 Codex 실행 및 결과 수신까지 확인했다.
- **자동 검증:** [v0.1.5 CI](https://github.com/neuwcodebox/strandock/actions/runs/51722345450), [서명 릴리스](https://github.com/neuwcodebox/strandock/actions/runs/51722350320), [README 개편 후 main CI](https://github.com/neuwcodebox/strandock/actions/runs/51729239720) 성공. 두 CI의 7개 작업(Windows/Linux 테스트·설치 계약, 3개 대상 cross-build, Claude 브리지, Docker readiness)이 모두 통과했다. 운영자 검토 폼 수정 후 [PR CI](https://github.com/neuwcodebox/strandock/actions/runs/51775538563)와 [main CI](https://github.com/neuwcodebox/strandock/actions/runs/51775861386)의 7개 작업 및 [v0.1.6 서명 릴리스](https://github.com/neuwcodebox/strandock/actions/runs/51776039044)도 모두 성공했다. 실제 장기 실행·장애 복구·OS 자동 시작 등을 대신하지 않는다.
- **발견한 문제·잔여 검증:** v0.1.5의 운영자 검토 폼에서 `origin mismatch` 발생([#12](https://github.com/neuwcodebox/strandock/pull/12) 수정, v0.1.6 운영 갱신 후 실제 브라우저 인증·승인·Codex 실행 완료 확인). 같은 초안의 중복 승인 거부는 실환경에서 추가 확인한다. 실제 Codex 일반 질문 도구는 기본 세션에서 노출되지 않아 입력·Provider 승인 응답은 미검증이다. 실행 중 서버/Worker/Provider 재시작·한도 회복, Webhook, 장기·복합 background 및 실행 중 갱신 drain·실패 롤백·백업 복원, OAuth 갱신/취소, Claude 실계정은 아래 우선순위에 따라 확인한다.

## 개발 단계

<!-- 목표 일정과 가용 시간을 고려해 단계의 범위·우선순위를 조정한다. 가까운 작업만 상세화한다. 각 단계에서 구현하거나 검증할 F/N을 관련 요구사항에 적고, 완료 기준과 연결한다. 완료한 단계에는 확인 결과 요약과 근거 링크를 남긴다. -->

### P1. 공식 Provider 계약 및 구현 기반 검증

- **목표:** 확정된 요구를 실제 App Server/공식 SDK·OS·MCP 계약에 연결하고 구현에서 불필요한 추측을 줄인다.
- **관련 요구사항:** F1~F11, N1~N6
- **선행 조건:** 본 문서, [요구사항](SPEC.md), [기술 설계](TECH.md).
- **상태:** 구현 기반 검증 완료 / 실제 Codex 기본 흐름 확인(P6)
- **주요 작업:**
  - [x] 설치된 Codex CLI 버전 및 공식 JSON schema, initialize/model/list/account/read 계약 확인. 실제 인증된 Turn과 짧은 persistent goal은 P6에서 확인했으며 장기·복합 goal 흐름은 추가 검증한다.
  - [x] 공식 backgroundTerminals 및 요청 schema 대조, fixture에서 Turn 완료 후 터미널 상태와 질문 응답 연결 검증. 실 Provider의 유한 background 완료·중단은 P6에서 확인했으며 복합 요청 및 장기 작업은 추가 검증한다.
  - [x] 안정 버전 Codex App Server 및 Worker 전용 작업 경로에서 사용자 인증·기본 권한 설정을 사용하는 방식과 Windows/Linux 설치·서비스 방식을 확정. 실제 등록 및 기본 작업은 P6에서 확인했으며, 부팅/로그인 자동 시작·갱신/복구는 P6의 잔여 검증으로 둔다.
  - [x] Claude Code 공식 SDK 세션·모델·스트리밍·permission·중단·재개 및 task 이벤트 계약을 검토하고 선택 브리지 구현.
  - [x] 공식 MCP SDK Streamable HTTP, 인증 분리, 초안/운영자 승인, 요청·결과·이벤트 계약 구현 및 실제 MCP 클라이언트 통합 테스트. ChatGPT OAuth MCP 연결은 P6에서 확인.
  - [x] Go 프로젝트 구조, SQLite 단일 프로세스, 32 슬롯, 20 GiB/30일 보존 정책, durable ACK 및 포맷터·go vet·CI 구성.
  - [x] 명시 파일 전달을 채택하고 기존 외부 세션 등록은 격리 경계를 보존하기 위해 보류.
- **완료 기준:** 실제 Codex 계약·상태·복구/승인 한계가 기록되고 Provider-neutral 설계, 저장·전송·인증, OS별 운영 접근이 구현 가능한 형태로 확정되어 P2/P3에 착수할 수 있다.
- **검증·완료 근거:** [최초 검증 기록](history/2026-12-25-P1-provider-validation.md)의 공식 스키마·초기화·모델 목록 조회를 기반으로 구현했다. 이후 [#5](https://github.com/neuwcodebox/strandock/pull/5), [#6](https://github.com/neuwcodebox/strandock/pull/6)에서 실험적 신뢰 필드 요구와 강제 비신뢰 설정을 제거하고 Codex의 기본 신뢰·권한·샌드박스와 일반 질문 동작을 보존하도록 변경했다. 안정 버전 0.180.0의 실제 Turn 실행·재개는 P6에서 확인했다.

### P2. 중앙 서버와 Worker 등록
- **목표:** 실제 Worker를 중앙 서버에 안전하게 연결하고 등록 정보와 내부 작업 공간 루트·용량/보존 설정을 관리한다.
- **관련 요구사항:** F1, F2, F7, N2~N6
- **선행 조건:** P1
- **상태:** 구현 및 통합 테스트 / 운영 Windows amd64·Linux arm64 등록·조회 확인
- **주요 작업:** Go Server/Worker/CLI 기반, SQLite 마이그레이션과 볼륨, 개별 Worker 등록 인증·상시 연결/heartbeat 재연결·capability 수집과 기본 모델/effort 설정 및 구성 가능한 병렬 슬롯, CLI 등록·수정·해제, Thread 내부 작업 공간 루트·용량 관리 기본 설정, HTTP/MCP Worker 조회 및 온라인/실행 준비 상태 구분.
- **완료 기준:** 실제 Windows/Linux Worker 등록·조회와 인증 거부, 재접속 및 작업 공간 루트·설정 검증이 가능하다.
- **검증·완료 근거:** 일회용 등록, Worker 탐색, WebSocket, heartbeat와 재연결, 구성, 저장소 관리. Linux loopback 테스트 및 CI cross-build에 더해 운영 Windows amd64/Linux arm64 Worker의 병행 등록·온라인·Provider 실행 준비 및 작업 완료를 확인했다. 실제 자동 시작·재접속 및 장애 복구의 전체 흐름은 P6.

### P3. Codex Provider 및 Thread 실행·제어
- **목표:** MCP/HTTP/CLI에서 실제 Codex에 위임하고 기존 Thread를 이어갈 수 있다.
- **관련 요구사항:** F2~F4, F6, N1~N3, N5, N6
- **선행 조건:** P1, P2
- **상태:** 구현 및 프로토콜 테스트 / 실제 기본 실행·재개·동시 작업·제어 및 운영자 초안 승인 확인 / Provider 질문·권한 승인 검증 진행
- **주요 작업:** 공식 App Server 어댑터, 세션·Turn 매핑/실행, Thread별 독립 Workspace 자동 생성, 직접 실행 및 읽기/검색/재개/지시/중단, Provider 질문·선택지·응답 매핑/승인 경로 및 다른 Thread 비차단, 모델·effort 시작/재개 설정, 초안 등록·검토·일회 실행, 운영자 승인 페이지(패스키 등록·로그인·복구, 브라우저 세션, 초안·승인·질문 폼), 사람이 읽기 쉬운 CLI와 자동화용 JSON 출력.
- **완료 기준:** Windows/Linux 실제 Provider에서 독립 작업 폴더 병렬 실행과 각각 작업 완료 및 같은 Thread 재개(모델·effort 유지/변경 포함), 입력/승인 처리, 중단 및 경합 방지, 초안 전용 권한·불변 요청과 승인 전 실행 거부가 검증된다.
- **검증·완료 근거:** 공식 MCP SDK 연동, 가상 Provider와 Thread 재개·입력·병렬 실행·초안 승인·중복 방지, App Server 프로토콜 fixture의 실제 subprocess 테스트, CLI HTTP 경계와 운영자 검토 페이지의 인증·응답·만료 및 stale request 방지 테스트. 실제 Windows/Linux Codex 작업 시작·결과 조회와 같은 Thread에서 이전 파일을 읽는 재개를 확인했다. 실제 독립 폴더 동시 실행, 동일 요청 ID 재사용 시 기존 Thread/Execution 반환, 모델·effort 변경 후 재개, steer 후 요청한 결과 변경 및 중단 상태를 확인했다. v0.1.6에서 운영자 초안 검토·승인 후 실제 Codex 실행·결과 수신을 확인했다. 격리된 HTTPS 역방향 프록시와 Chromium 가상 인증기로 패스키 등록·원래 링크 복귀·브라우저 세션 재사용, 리비전·오리진·CSRF·만료 검증, 단일 실행 접수 및 Provider 입력·승인 경로를 검증한다. 실제 Windows Hello·휴대전화 및 Provider 계정 검증은 P6에 남긴다.

### P4. 무인 실행·복구 및 이벤트 전달
- **목표:** 사용자가 제출한 작업이 연결·일시 오류로 조용히 중단되지 않고 실제 결과를 전달한다.
- **관련 요구사항:** F2~F6, N1~N3, N5, N6
- **선행 조건:** P2, P3
- **상태:** 구현 및 장애 경계 테스트 / 실제 유한 background 완료·중단 및 짧은 goal 확인 / 운영 장애·장기 실행 검증 대기
- **주요 작업:** durable 명령/실행 요청/대기열/이벤트·outbox 및 질문/답변, offline 대기 만료와 취소, 상시 Worker 재연결, 상태 재조정·개별 실행 장애 격리, Turn과 잔여 배경 작업/goal/하위 에이전트 수명 및 완료/중단 범위 처리, 크리티컬 차단과 복구 가능 오류 분류(한도 회복·호스트/Provider 재시작 포함), Provider native 지속 실행·재개 활용, 실제 진척에 맞춘 재시도와 중복 방지, 통지 대상과 Webhook 및 커서 조회, 알림 실패 재시도·요청별 대상 및 별도 전송 상태, 대화/결과·미전송 필수 이벤트 보존, 요청별 결과/검증 근거·차단 표시, Thread별 용량·보존 관리 및 정리 경쟁 방지.
- **완료 기준:** 서버 미가동 상태의 Worker 기동/계속 재연결, 연결 단절, 서버/Worker/Provider 재시작, 일시 장애·한도 회복, 정상 장시간 실행, 오프라인 대기 만료/중단, 중복 전송·복구 불가 상황에서 요구된 동작·결과 및 통지가 확인된다. 수신기 중단 후 복구/재전송과 질문/답변·대기·실행·통지 상태가 독립적으로 관찰된다. 넉넉한 동시 실행 테스트에서 한 Thread의 Provider 오류/비정상 종료·질문 대기·과다 출력·Webhook 실패가 Server/Worker 또는 다른 Thread에 전파되지 않는다. Turn 완료 후 유한/상시 백그라운드 실행, 하위 에이전트, 공식 goal 후속 Turn 등을 구분하고 정확한 완료·중단·업데이트·정리 동작을 확인한다. 불확실한 실행을 중복 재시작하지 않는다. 정책에 따른 비활성 공간 정리와 활성·보존 공간 보호, 정리 후 상태, 여유 확보 실패 통지를 검증한다.
- **검증·완료 근거:** durable 명령/이벤트, 연결 단절 후 재연결, 오프라인 만료와 통지 상태, Turn 이후 유한 백그라운드 작업을 fixture로 검증. Worker별 이벤트/초안 보존량·속도 한도 및 만료/진행 델타 정리를 테스트했다. 실제 Linux Codex에서 Turn이 종료된 뒤 유한 background의 `active`/`finished` 상태와 후속 Turn을 관찰했고 산출물로 완료를 확인했다. 별도 background 실행을 중단해 `interrupted` 상태를 확인하고 예정 산출물의 미생성을 같은 Thread 재개 후 읽기 전용 파일 존재 확인으로 검증했다. 짧은 persistent 요청의 완료 및 Provider의 goal 완료 보고도 확인했다. 실제 장시간 모델/하위 에이전트/한도/서비스 장애 및 장기 용량 검증은 P6.

### P5. 릴리스, 자동 시작·Worker 업데이트
- **목표:** 운영자가 서버 배포와 초기 Worker 등록만으로 반복 운영할 수 있다.
- **관련 요구사항:** F1, F7, F8, N2~N6
- **선행 조건:** P2, P3, P4
- **상태:** v0.1.5 및 v0.1.6 서명 릴리스·운영 반영, Windows amd64/Linux arm64 자동 갱신 확인 / 실행 중 drain·복구 검증 대기
- **주요 작업:** 게시 이미지 기반 Docker/Compose와 일관된 백업/복구, 버전·체크섬·공개키를 고정한 Windows PowerShell/Linux 셸 간편 설치·초기 설정(등록 및 접속·Provider 준비 진단), Windows 로그인/부팅 및 Linux systemd 설치·상태·해제, cross-platform release와 서명, Worker 버전 협상·안전한 종료/drain·갱신·롤백·오프라인 복귀 시 갱신과 서명 신뢰 루트/마이그레이션 복구, 릴리스 자동화/문서.
- **완료 기준:** 실제 Windows/Linux Worker 간편 설치·초기 설정·자동 시작·실행 준비 진단, 업데이트 drain 중 실행 및 접수 보호, 성공/실패 롤백, 안전한 데이터 보존, 서버만 갱신한 뒤 호환 Worker 자동 갱신이 관찰된다.
- **검증·완료 근거:** Docker/Compose 및 빌드, CLI 등록·서비스, OS별 릴리스·서명·해시/버전 검증, drain·supervisor 롤백 경로를 구현. 서명 테스트와 CI, 실제 Linux CLI 서버 교체 및 서명 Worker 자동 갱신·실패 롤백을 검증했다. 릴리스 설치 파일 생성과 체크섬 불일치·기존 설치 보호·등록/진단 계약을 fixture로 검증한다. [v0.1.5](https://github.com/neuwcodebox/strandock/releases/tag/v0.1.5) 릴리스 발행, 운영 Server 배포, Windows amd64/Linux arm64 Worker의 v0.1.5 연결과 실제 실행을 확인했다. [#7](https://github.com/neuwcodebox/strandock/pull/7)의 설정 자동 반영·안전한 재시작 및 버전별 실행 파일 배치는 자동 테스트로 검증했다. v0.1.6은 서명 릴리스 발행 후 운영 Server 이미지만 교체했고, 개별 Worker 수동 조작 없이 Windows amd64/Linux arm64의 버전이 v0.1.5에서 v0.1.6으로 변경되고 연결·Provider 준비가 복구됨을 MCP 조회로 관찰했다. 실제 부팅/로그인 자동 시작 및 갱신 중 실행 보호(drain)·실패 롤백은 별도 확인한다.

### P6. 첫 실사용 종단 간 검증·릴리스
- **목표:** 플랫폼과 클라이언트가 달라도 사용자에게 작업 결과가 도착하는 형태로 첫 릴리스를 완성한다.
- **관련 요구사항:** F1~F8, N1~N6
- **선행 조건:** P3, P4, P5. P1에서 첫 릴리스에 포함하기로 한 선택 기능은 P8의 해당 범위까지 검증.
- **상태:** 기본 종단 간 실사용 확인 및 릴리스 완료 / 전체 완료 기준의 잔여 실환경 검증 진행
- **주요 작업:** 운영 Server 및 실제 Windows/Linux Worker의 기본 실행 경로 확인에 이어, 실제 MCP 클라이언트에서 모델·effort 변경/중단/질문·승인과 이벤트 전달, 장애·업데이트·백업 복구를 검증한다. 작업 제출 후 클라이언트가 종료된 상태에서 실제 결과가 Webhook/후속 조회로 전달되는 무인 시나리오(긴 정상 병렬 실행, 서버 미가동 상태의 Worker 기동/복구, 개별 작업 장애 격리, Turn 종료 후 잔여 실행, 대기/호스트 재시작, 알림 재전송, 실제 사용자 조치 필요)를 확인한다. 결과 검증 및 문서·사용자 설치 CLI 예제를 갱신한다.
- **완료 기준:** 실제 목표 머신에서 원격 작업 결과와 후속 스레드 맥락, 에러 발생 시 통지, 반복 터치 없는 자율 실행이 검증되고 핵심 F/N의 증거가 남는다. CI 성공만으로 완료하지 않는다.
- **검증·완료 근거 (2026-12-25):**
  - **실환경:** v0.1.5 운영 배포, Windows amd64/Linux arm64 Worker 온라인 및 인증된 Codex 실행. 각 플랫폼의 전용 작업 공간에서 파일을 생성·검증하고 같은 Thread를 재개하여 파일이 유지됨을 확인했다. ChatGPT에서 OAuth 연결 후 작업 위임·조회·재개 및 Linux Kubernetes 서비스 현황 조사를 수행해 결과를 수신했다. 첨부 문서 검증 작업도 완료됐다. 운영 조회 및 완료된 실행 기록에 근거하며 개인 환경 식별 정보나 작업 원문은 공개하지 않는다. 모델의 결과 보고는 Server의 독립적인 사실 검증을 의미하지 않는다.
  - **추가 실사용 테스트:** Windows amd64와 Linux arm64에 테스트 스레드 5개를 동시에 실행했다. 명시 첨부 입력의 바이트 검증, 양 플랫폼 산출물 요청 및 실제 payload 바이트 일치, 같은 요청 ID로 재요청 시 기존 실행 반환, 모델/effort 변경 후 동일 Thread 재개, 실행 중 steer 결과 반영 및 중단, 짧은 persistent 요청 완료, 유한 background 종료·후속 Turn·실제 파일 회수 및 별도 background 실행 중단 후 예정 파일 미생성을 확인했다. 일반 질문 테스트는 native `request_user_input` 도구 미노출을 보고하고 `blocked`로 종료되어 질문 답변은 검증하지 못했다(다른 작업은 완료). 초안 생성/조회 시 실행 ID가 없음을 확인했으나 실제 승인 폼은 `origin mismatch`로 차단되었다. [#12](https://github.com/neuwcodebox/strandock/pull/12)에서 정확한 Origin·CSRF 검증은 유지하고 Referrer-Policy를 수정하고 v0.1.6을 배포했다. Server 갱신과 Worker 자동 갱신 이후 이전의 실행 전 초안과 원래 요청 내용이 유지됨을 조회로 확인했다. 갱신 전 Windows Thread를 갱신 후 재개하여 원래 입력·산출물의 바이트 일치를 확인했다. 배포 전 시작한 120초 테스트는 정상 완료했으나 갱신 시작과의 중첩은 관찰하지 못했으므로 실행 중 drain·재연결 검증으로 간주하지 않는다. 실제 Chromium 브라우저에서 별도의 비실행 검증 경로로 가짜 토큰을 제출해 Origin 오류 대신 정상적인 토큰 거부 응답이 반환됨을 확인했다. 이후 실제 운영자가 보존된 초안을 승인하자 Thread/Execution ID가 연결되고, `queued`→`started`→`turn.started`→`message.completed`→`thread.execution.completed` 이벤트와 `completed` 상태, 예상 결과 `DRAFT_APPROVAL_OK`를 MCP에서 확인했다. 동일 초안에 대한 중복 승인 거부 및 실제 Provider 권한 승인은 별도 확인한다.
  - **자동 검증:** OAuth discovery/DCR·일회용 연결 코드·PKCE·토큰 갱신/취소·MCP 리소스 격리([#8](https://github.com/neuwcodebox/strandock/pull/8)), 브라우저 callback CSP 회귀 테스트([#9](https://github.com/neuwcodebox/strandock/pull/9)). P2~P5의 fixture와 CI, [최초 검증 기록](history/2026-12-25-P1-provider-validation.md)도 참고한다. [#10](https://github.com/neuwcodebox/strandock/pull/10)에서 한·영 README를 실제 설치·사용 흐름에 맞게 갱신했다.
  - **추가 확인:** 아래 우선순위별 실환경 검증 항목을 충족하기 전에는 P6 전체 완료로 간주하지 않는다.

### P7. Claude Code Provider 연동
- **목표:** Codex 다음으로 Claude Code를 동일한 Worker와 Thread 관리 경험에서 사용할 수 있게 한다.
- **관련 요구사항:** F1, F3~F6, F10, N1~N3, N5, N6
- **선행 조건:** P1, P6, 실제 Claude 사용 권한.
- **상태:** 선택 어댑터 구현 / 실계정 확인 대기
- **주요 작업:** 공식 로컬 Agent SDK/CLI의 실제 세션·인증·권한·스트리밍·중단 기능 검증, 적절한 어댑터 구현, capability·기존 API 계약 확인, 실제 Provider 통합 및 재개 테스트.
- **완료 기준:** Claude Worker의 기본 Thread 실행·재개·상태/이벤트가 별도의 클라이언트 전용 구현 없이 동작하며 지원 기능의 차이가 올바르게 보고된다.
- **검증·완료 근거:** 공식 TypeScript Agent SDK 브리지, 세션·모델·질문/permission·중단 및 백그라운드 이벤트 매핑. 의존성 lock/syntax CI; 실제 Claude 로그인 환경에서 실행·재개 확인 필요.

### P8. 선택적 아티팩트 및 기존 세션 등록
- **목표:** 사용자 입장에서 가치가 있는 단순한 파일 입출력·이미 존재하는 Provider 세션 연동 제공.
- **관련 요구사항:** F9, F11, N2~N6
- **선행 조건:** P1, P3. Claude 기존 세션은 P7 이후.
- **상태:** 실제 파일 첨부·산출물 회수 확인 / 기존 세션 등록 보류
- **주요 작업:** 합리적 범위 및 보안·공식 API 제공 여부 확인, 적용 가능하면 명시적 파일 첨부·산출물 전달 및 선택 세션 등록, 경로·권한·무결성·기존 상태 확인.
- **완료 기준:** 지원 대상의 실제 파일 입출력·세션 이어가기 검증, 불포함 범위가 있다면 이유와 재개 조건을 기록.
- **검증·완료 근거:** 경로 이탈·파일 크기·파일 전달 테스트를 통과했다. 운영 Worker에서 명시 첨부된 문서 읽기·검증 및 전용 작업 공간 파일 생성·재개 후 유지가 확인됐다. Windows amd64/Linux arm64에서 동일 입력 파일을 첨부해 작업 결과를 생성하고 클라이언트에서 실제 산출물 payload를 요청·회수해 바이트 일치를 확인했다. 장기 보존 만료 후 동작은 별도 확인한다. 임의 기존 세션/외부 프로젝트 직접 등록은 독립 Workspace 계약과 충돌하므로 제외한다.

## 바로 이어갈 작업

<!-- 새 세션에서도 바로 착수할 수 있도록 다음 행동과 참고할 위치를 기록한다. -->

- **대상 단계:** P6의 잔여 검증, P8의 파일 입출력 검증, P7의 Claude 실계정 검증. 이미 확인한 기본 실행·재개·동시 작업·파일 전달·일반 제어·유한 background·짧은 goal은 변경 회귀 확인 시에만 반복한다.
- **우선순위 높음 — 실행 제어·무인 운영:**
  - [ ] 일반 질문 도구가 제공되는 실제 Provider 환경에서 질문 응답 및 운영자 승인 분리를 검증한다. 기존 릴리스의 초안 승인 후 실제 실행은 확인했다. 패스키 버전은 Windows Hello와 휴대전화에서 등록·로그인·원래 링크 복귀를 확인하고 실제 Provider 계정에서 질문 응답과 권한 요청을 검증한다.
  - [ ] 서버 연결 단절·Server/Worker/Provider 재시작 후 실행 상태/파일/결과 복구, 중복 실행 방지, 한도·오프라인 대기 및 복구 불가 시 명확한 차단을 확인한다.
  - [ ] 클라이언트 종료 후 Webhook 완료/실패/질문 알림 수신 및 수신기 장애 후 재전송, 후속 결과 조회를 확인한다. OAuth access token 만료 후 갱신 및 취소·재연결도 실클라이언트에서 확인한다.
- **우선순위 중간 — 장시간 실행·운영 수명 주기:**
  - [ ] 장시간 persistent goal 후속 Turn·하위 에이전트·복합/상시 background 감독 및 장시간 병렬 작업을 검증한다.
  - [ ] Windows 로그인·Linux 부팅 자동 시작, 설정 반영/서비스 재시작, 서명 Worker 갱신 중 작업 유지(drain)·실패 롤백, 서버/Worker 백업 복원을 통제된 환경에서 확인한다. Linux amd64 운영 검증도 대상 환경이 확보되면 진행한다.
  - [ ] 장기 저장 공간 사용·보존 만료와 활성·보호 작업 공간 보존을 확인한다(P8).
- **후속 — 선택 기능:**
  - [ ] Claude 실계정이 제공되면 실행·재개·질문/권한·중단 및 background 상태를 확인하고 Codex와의 capability 차이를 기록한다(P7).
  - [ ] 추가 MCP 클라이언트 호환성은 각 사용처가 필요해질 때 확인한다.
- **참고할 위치:** [README](../README.md), [최초 검증 기록](history/2026-12-25-P1-provider-validation.md), [TECH](TECH.md).

## 보류한 범위

<!-- 관련 요구·단계와 보류 이유, 다시 진행할 조건을 기록한다. -->

### 기존 세션 등록
- **관련 요구·단계:** F11, P8
- **보류 이유:** 일반 기존 세션은 외부 프로젝트와 작업 경로를 공유하므로 한 Thread에 하나의 격리된 Workspace를 보장하기 어렵다.
- **재개 조건:** Provider가 세션과 작업 경로의 안전한 이전을 공식적으로 지원하고 격리·동시 실행 계약을 지킬 수 있을 때 도입한다.
