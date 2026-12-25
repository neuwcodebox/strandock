# Strandock 개발 계획

## 현재 상태

<!-- 구현 상태와 검증 범위를 구분해 어디까지 확인했는지 밝힌다. -->

단일 서버와 Windows·Linux 워커의 기본 위임 흐름은 운영 릴리스에서 확인했다. 운영 근거의 기준은 v0.1.6이다. 검토 대상인 [PR #13](https://github.com/neuwcodebox/strandock/pull/13)의 브라우저 검토와 Provider 응답 계약은 자동 검증에 포함된다. Claude 브리지는 사용할 수 있는 선택 구성으로 구현되어 있으며, 실제 인증 계정에서의 실행 검증은 남아 있다.

## 개발 단계

<!-- 단계의 범위, 관련 F/N과 완료 근거를 연결한다. 가까운 작업은 남은 검증에 상세히 적는다. -->

| 단계 | 관련 요구사항 | 진행 상태와 종료 근거 |
| --- | --- | --- |
| **P1. 구현 기반 검증** | F1–F11, N1–N6 | 공식 MCP·Provider 계약과 설치 방식을 확인했다. Codex 공식 스키마·initialize·model/list·account/read, 실제 SDK 및 모델 탐색, 별도 Linux Server/Worker 프로세스와 프로토콜 fixture 결과를 [초기 검증 기록](history/2026-12-25-P1-provider-validation.md)에 보존한다. 실제 기본 Codex 실행은 P6에 기록한다. |
| **P2. 서버와 워커 연결** | F1, F2, F7, N2–N6 | 일회용 등록·인증 거부, heartbeat·WebSocket·재연결, 기본 설정과 저장 경계를 구현하고 통합 테스트했다. 운영 Windows amd64·Linux arm64의 병행 등록과 준비 상태를 확인했다. 자동 시작과 긴 단절 뒤 복구는 P6의 운영 검증에 포함한다. |
| **P3. 실행과 제어** | F2–F4, F6, N1–N3, N5, N6 | CLI/HTTP/MCP, 공식 App Server subprocess fixture, 스레드 재개·동시 실행·질문 및 초안 검토의 외부 계약을 검증했다. 실제 모델 설정·지시·중단과 초안 실행은 P6에서 확인했다. 실계정의 Provider 입력·권한 승인과 물리 인증기는 추가 확인한다. |
| **P4. 복구·무인 실행·통지** | F2–F6, N1–N3, N5, N6 | 명령·이벤트·outbox의 내구 저장, 오프라인 만료, 백그라운드 감독·제어, 저널 재조정 및 용량 한도에서의 상태 보호를 fixture로 검증했다. 실제 유한 백그라운드 실행과 짧은 goal은 확인했다. 장기 작업과 장애·통지 회복은 P6에서 확인한다. |
| **P5. 설치·갱신·복구** | F1, F7, F8, N2–N6 | v0.1.5와 v0.1.6을 서명해 배포했다. 스크립트의 설치·체크섬 불일치·기존 설치 보호와 OS별 자동 시작 계약은 CI에서 확인한다. [설정 반영·안전한 재시작 및 버전별 바이너리 배치](https://github.com/neuwcodebox/strandock/pull/7)는 자동 테스트로 검증했다. Linux CLI 검증 환경에서 서버 교체, 서명된 워커 갱신과 실패 롤백을 확인했다. 운영 장치에서 실행과 겹치는 drain·실패 롤백·백업 복원은 P6에서 확인한다. |
| **P6. 대상 환경의 종단 간 검증** | F1–F8, N1–N6 | 운영 릴리스의 기본 경로는 확인했다. [실환경 근거와 남은 검증](#p6-첫-실사용-종단-간-검증릴리스)을 기준으로 예외 흐름을 확인한다. |
| **P7. Claude Code 실계정 검증** | F1, F3–F6, F10, N1–N3, N5, N6 | 공식 Agent SDK 브리지와 모델 조회, 세션·스트리밍·질문·권한·백그라운드 이벤트 매핑이 있다. 의존성·문법·브리지 테스트가 CI에 포함되며 실제 계정에서 실행·재개·제어와 기능 차이를 확인해야 한다. |
| **P8. 파일 전달과 기존 세션** | F9, F11, N2–N6 | 경로·용량·무결성을 자동 검증했고 양 플랫폼의 실제 첨부와 산출물 회수도 확인했다. 장기 보존 만료는 검증 대상이다. 기존 세션 등록은 Provider가 작업 경로의 안전한 이전과 독립 소유를 공식 지원하는 경우 검토한다. |

### P6. 첫 실사용 종단 간 검증·릴리스

#### 대상 환경에서 확인한 동작

운영 검증은 2026-12-25의 v0.1.5–v0.1.6 배포, Windows amd64·Linux arm64 워커와 인증된 Codex CLI 0.180.0에 해당한다. 작업 환경의 식별 정보와 원문 대신 실행 상태·이벤트·파일의 관찰 결과를 근거로 삼는다.

| 검증 | 관찰한 결과 |
| --- | --- |
| 연결과 위임 | ChatGPT의 OAuth MCP 연결에서 워커 탐색, 작업 시작·읽기·재개가 동작했다. Linux의 Kubernetes 서비스 현황을 조사한 결과와 첨부 문서 검증 결과를 받았다. 모델 보고는 서버의 독립 사실 검증과 구분한다. |
| 독립 실행과 파일 | 두 플랫폼에 테스트 스레드 5개를 동시에 실행했다. 전용 공간에서 파일을 생성하고 같은 스레드로 재개한 뒤 파일 유지 여부를 확인했다. 명시 입력 첨부의 바이트와 양 플랫폼에서 회수한 산출물의 payload를 대조했다. |
| 재개와 제어 | 동일 요청 ID에는 기존 Thread/Execution이 반환됐다. 모델·추론 설정을 바꿔 같은 스레드를 재개했고, 실행 중 지시가 결과에 반영되는 것과 중단 상태를 확인했다. |
| 목표와 잔여 작업 | 짧은 persistent goal의 완료를 확인했다. Linux Codex에서 턴 종료 뒤 유한 작업의 `active`·`finished`와 후속 턴을 관찰하고 산출물을 회수했다. 별도 백그라운드 실행을 중단한 뒤 같은 스레드에서 예정 산출물이 생성되지 않았음을 읽기 전용으로 확인했다. |
| 서버 교체와 워커 갱신 | v0.1.6 운영 배포에서는 서버 이미지만 교체했다. MCP에서 양 플랫폼 워커가 v0.1.5에서 v0.1.6으로 갱신되고 연결·Provider 준비가 돌아오는 것을 관찰했다. 이전 초안의 요청 내용이 보존됐고, Windows 스레드 재개 후 입력과 산출물 바이트도 일치했다. 배포 전 시작한 120초 작업은 완료했지만 교체와 실행의 중첩은 관찰하지 못했다. |
| 초안 검토에서 실제 실행까지 | v0.1.5에서 생성·조회한 초안에는 실행 ID가 없었고 브라우저 폼은 Origin 오류로 차단됐다. [공개 오리진 검증 수정](https://github.com/neuwcodebox/strandock/pull/12)을 포함한 v0.1.6에서 별도의 비실행 Chromium 검증으로 잘못된 토큰이 정상 거부되는 것을 확인했다. 실제 운영자가 보존된 초안을 승인하자 Thread/Execution ID가 연결됐고, `queued` → `started` → `turn.started` → `message.completed` → `thread.execution.completed`, 최종 `completed`와 예상 결과 `DRAFT_APPROVAL_OK`를 MCP로 확인했다. |
| Provider 입력 환경 | 실제 Codex의 기본 세션에서 `request_user_input`이 노출되지 않아 해당 테스트는 `blocked`로 종료됐다. 실계정의 일반 질문 응답과 권한 승인 검증이 남아 있다. |

#### 자동 검증의 범위

- **프로토콜과 장애 경계.** 공식 MCP/HTTP와 SQLite를 사용하는 loopback 테스트, Codex JSON-RPC subprocess fixture에서 재연결·응답·중복 요청, 대기 만료, 실행 제어, 파일 경계, 저장 압박과 긴급 제어를 확인한다. 최초 항목과 제약은 [검증 기록](history/2026-12-25-P1-provider-validation.md)에 보존한다.
- **인증과 브라우저.** OAuth discovery·동적 등록·일회용 코드·PKCE·갱신·취소·리소스 격리와 callback CSP를 테스트한다. HTTPS 역방향 프록시와 Chromium 가상 인증기로 공개 오리진, 링크 복귀, 세션 재사용·만료·복구, CSRF·리비전·중복 초안 승인, CLI 권한 분리 및 Provider 응답을 확인한다. 같은 세션에서 네이티브 요청 ID가 후속 실행에 재사용돼도 이전 폼은 거부되고 새 응답과 재시도는 한 번만 전달된다. 실제 휴대전화·Windows Hello는 아래 대상 장치 검증에 포함한다. [OAuth 검증](https://github.com/neuwcodebox/strandock/pull/8) · [callback 검증](https://github.com/neuwcodebox/strandock/pull/9) · [브라우저 계약](https://github.com/neuwcodebox/strandock/pull/13)
- **릴리스와 CI.** CI는 Windows/Linux 테스트·설치 검증, 3개 대상 교차 빌드, Claude 브리지, 컨테이너 readiness의 7개 작업을 실행한다. 아래 실행 기록은 모두 성공했다. 브라우저 가상 인증기 검증은 PR #13의 Linux 테스트 작업에 포함된다.

| 기준 | 확인한 기록 |
| --- | --- |
| v0.1.5 운영 릴리스 | [CI](https://github.com/neuwcodebox/strandock/actions/runs/51722345450) · [서명 릴리스](https://github.com/neuwcodebox/strandock/actions/runs/51722350320) · [README 변경 후 main CI](https://github.com/neuwcodebox/strandock/actions/runs/51729239720) |
| v0.1.6 운영 릴리스 | [검토 폼 PR CI](https://github.com/neuwcodebox/strandock/actions/runs/51775538563) · [main CI](https://github.com/neuwcodebox/strandock/actions/runs/51775861386) · [서명 릴리스](https://github.com/neuwcodebox/strandock/actions/runs/51776039044) |
| PR #13 검토 기준 | [초기 CI](https://github.com/neuwcodebox/strandock/actions/runs/51782218697) · [검토 기준 커밋 CI](https://github.com/neuwcodebox/strandock/actions/runs/51783691135) |

## 남은 대상 환경 검증

<!-- 다음 세션에서 착수할 수 있도록 환경, 시나리오와 통과 기준을 남긴다. -->

| 우선순위와 단계 | 확인할 시나리오와 완료 조건 |
| --- | --- |
| **높음 · P3, P6** | 입력 도구가 노출되는 인증된 Provider에서 질문 답변과 권한 승인을 해당 실행에만 적용한다. Windows Hello와 휴대전화에서 패스키 등록·로그인·원래 링크 복귀, 복구와 폐기를 확인한다. 배포 환경에서 이미 승인한 초안을 다시 제출해 새 실행이 생기지 않는지 확인한다. |
| **높음 · P4, P6** | 서버 미가동 상태에서 워커를 기동하고, 실행 중 연결 단절과 서버·워커·Provider 재시작, 일시 장애 및 한도 회복을 재현한다. 파일·상태·결과의 보존, 중복 없이 가능한 복구, 불확실한 경우의 차단을 확인한다. 오프라인 대기·만료와 한 실행의 과부하가 다른 작업으로 번지지 않는 동작도 확인한다. |
| **높음 · P4, P6** | 작업을 의뢰한 클라이언트를 종료한 뒤 완료·실패·질문 웹훅을 받는다. 수신기 장애 후 재전송과 커서 조회로 결과를 회수한다. 실제 MCP 클라이언트에서도 OAuth 만료·갱신·취소와 재연결을 확인한다. |
| **중간 · P4, P6** | 장시간 동시 실행, persistent goal의 후속 턴, 하위 에이전트와 유한·상시 백그라운드 작업을 감독한다. 상시 서비스의 준비 결과, 뒤늦은 장애 통지 및 실행 중단의 소유권 경계를 확인한다. |
| **중간 · P5, P6** | 실제 Windows 로그인·Linux 부팅 자동 시작, 설정 반영과 서비스 재시작, 작업 중 서명 갱신 drain·실패 롤백, 서버 및 워커 백업 복원을 확인한다. 대상 Linux amd64 운영 워커가 확보되면 등록·실행·업데이트를 확인한다. |
| **중간 · P8** | 장기 저장 압박과 보존 만료에서 비활성 공간만 정리되고 활성·보호 작업, 미전달 결과와 산출물이 남는지 확인한다. 정리 뒤 재개에 파일 소실이 표시되는지 확인한다. |
| **후속 · P7, P8** | Claude 실계정에서 모델·실행·재개·질문·권한·중단과 배경 상태를 확인한다. 추가 MCP 클라이언트는 실제 사용처에서 호환성을 확인한다. 기존 세션 등록은 공식 경로 이전과 격리가 성립할 때 재검토한다. |
