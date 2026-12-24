# Strandock — 기술 설계

## 전체 구조

<!-- 구성요소의 책임·소유 상태와 연결·데이터 흐름을 설명한다. -->

```mermaid
flowchart TD
    C[MCP client / HTTP client / CLI] -->|HTTPS| S[Strandock Server]
    H[Owner approval page] -->|HTTPS| S
    S --> D[(SQLite WAL + data volume)]
    S <-->|Authenticated outbound WSS| W1[Windows Worker]
    S <-->|Authenticated outbound WSS| W2[Linux Worker]
    W1 <-->|local stdio| P1[Codex App Server]
    W2 <-->|local provider interface| P2[Codex / future Claude]
    W1 --> L1[Local workspace + session store]
    W2 --> L2[Local workspace + session store]
```

### Server
- **책임·소유 상태:** 등록 Worker·Provider의 식별자와 상태 및 Thread 저장 공간 상태, 중앙 Thread/Turn 매핑, 실행 요청과 진행/결과 상태, 이벤트·전송 기록·승인/초안 및 릴리스 메타데이터. 권한 및 관리 API, MCP, Webhook, 최소한의 승인 페이지를 단일 프로세스에서 제공.
- **구현 방식:** Go 표준 HTTP, 공식 Go MCP SDK, SQLite WAL 및 데이터 볼륨. Provider 실행이나 별도 모델 추론을 하지 않는다.
- **관련 요구:** F1~F9, F11, N1~N6

### Worker
- **책임·소유 상태:** 안정적인 로컬 Worker ID와 자격 증명, 이름/설명·Thread 저장 공간 루트·용량/보존 설정, Provider 실행·실제 파일·세션 및 로컬 미전송 이벤트/명령 상태. 장치가 먼저 중앙 서버에 TLS WebSocket 연결을 맺는다.
- **구현 방식:** Go 네이티브 실행 파일, 프로세스와 연결 수명주기 관리, 내구성 있는 로컬 저장(경량 SQLite 또는 동등한 저의존성 저장소), OS의 자동 시작 도구. 서버 접속이 끊겨도 실행을 유지한다.
- **관련 요구:** F1~F11, N1~N6

### Provider
- **책임·소유 상태:** 각 로컬 AI 런타임의 세션 및 실행, 메시지와 도구 정책. 같은 Worker에 복수 Provider를 등록할 수 있고 Worker별 지원 기능을 보고한다.
- **구현 방식:** 공식 인터페이스 기반 어댑터. 첫 구현은 Codex App Server JSON-RPC/stdin·stdout, 후속 Claude Code는 공식 로컬 Agent SDK/CLI 연동을 우선 검토. Provider의 세션 저장·엔진·샌드박스·모델 탐색·권한·지속 실행·이벤트·재접속 기능을 재사용한다. 공통 기능을 억지로 동일하게 만들지 않는다.
- **관련 요구:** F1, F3~F6, F10, F11, N1, N3, N5

## 주요 경계와 계약

<!-- 외부 연동과 모듈 사이에서 유지해야 할 입출력·상태·실패 계약을 설명한다. -->

### Worker 등록, Thread 작업 공간과 연결 (F1, F2, F7, N2, N3, N4)

- **입력·출력:** 운영자 CLI로 짧은 유효기간의 일회용 코드를 발급하고 Worker에서 서버 URL, 이름, 설명을 지정해 등록한다. 코드 입력은 프롬프트나 안전한 전달 경로로 처리하고 로그·명령 이력에 남기지 않는다. Worker의 자격 증명을 보호된 로컬 저장소에 보관한다. 서버는 재등록 없이 Worker ID를 유지한다.
- **상태와 권한:** Worker는 주기적으로 heartbeat와 OS/arch·버전·Provider 가용 모델, 지원 추론 옵션 및 기능, 실행 중 개수와 가용 용량을 제공한다. Thread 전용 디렉터리와 보존 정책은 Worker 내부 상태로 관리한다. 루트는 운영자가 설정하고 생략하면 사용자 데이터 경로의 전용 루트를 초기화한다. 시작 요청은 Workspace ID나 외부 작업 경로를 받지 않고 Thread 고유 하위 폴더를 원자적으로 생성한다. 실제 경로는 Worker 내부 데이터로 유지한다. Git 프로젝트는 필요 시 전용 폴더에 clone하거나 격리된 worktree를 사용한다. 외부 프로젝트 직접 변경은 별도 명시 권한 및 충돌 관리가 필요하다. 다른 Thread의 경로 및 전용 루트 밖의 이탈은 검증한다.
- **실패 시 동작:** 접속하지 않은 Worker는 offline/last-seen 및 이전 보고값의 시각을 노출한다. 재연결 시 실제 실행 상태를 조정한다. 유효하지 않은 경로·Provider·인증·잘못된 버전은 오류로 구분한다. 오프라인에서는 시작 요청을 실행으로 간주하지 않으며 의도하지 않은 무기한 지연 실행을 하지 않는다.

### Thread, Turn과 실행 수명주기 (F3~F6, N1, N2, N5)

- **입력·출력:** Thread는 중앙 생성 ID, Worker ID, Provider ID, Provider 고유 세션 ID 및 실행 옵션을 연결하며, Worker는 Thread에 대응하는 전용 작업 공간 경로를 내부 관리한다. Turn ID는 실제 Provider Turn 또는 실행 시도와 매핑한다. 사용자가 위임한 한 요청은 Provider에서 하나 이상의 Turn/재시도로 완수할 수 있으나 별도 사용자가 관리해야 하는 Task 객체는 만들지 않는다. 특정 요청에 대한 실행 상태 및 결과를 영속화한다.
- **상태와 권한:** 요청은 accepted → queued/starting → running → completed 또는 blocked/failed/interrupted로 진행할 수 있다. recovering/retry-wait, input/approval-required, delivery status는 실제 관찰 상태와 구분한다. completed는 요청이 완료되고 가능한 검증 결과를 받았다는 의미이며 Thread 자체는 계속 재개할 수 있다. Provider 연결과 초안, 사용자 질문/승인 상태는 별도 식별자로 추적한다. 원래 Worker와 보존된 Thread 작업 공간 유지, 사용자가 선택한 모델·effort는 지원 여부 검증, 생략은 등록 기본값 또는 Provider 기본값. 동시에 같은 Thread에서 새로운 Turn을 열지 않고 실행 중 지시는 대상 Turn에 한정한다. 각 Thread는 독립 Workspace를 가지므로 Worker 용량 및 동시 실행 제한 내에서 병렬 실행한다. 동일 Thread의 실행은 직렬화한다. 외부 프로젝트 수정이나 기존 세션 등록 시의 경합 방지 가능성은 P1에서 검증한다.
- **실패 시 동작:** 서버와 Worker는 명령 durable ID/ack, 이벤트 원천 ID와 순서, 연결 epoch, 상태 대조로 중복/재연결을 제어한다. 정상 연결 중에도 Worker가 실행 및 이벤트를 로컬에 보존하고 누락분 재전송. 연결 단절이 실행 중단 신호가 되지 않는다. 동일 실행 요청 ID 재전송은 같은 결과로 수렴한다. Provider가 시작을 받았는지 불명확한 상태에는 세션 상태·결과 조회부터 수행하고 안전하지 않은 중복 실행은 금지한다. Worker/Provider 프로세스 재시작 후 같은 세션에서 재개 가능한 경우만 재개하고, 상태 손실이 있으면 명시적으로 통지한다.
- **자율 완료:** 프롬프트에 사용자 목표·제약·검증을 전달한다. Provider의 공식 goal/persistent 실행이 실제 지원되면 활용하고, 안전한 일시 오류는 지수 백오프·한도 리셋/재연결 등 확인된 조건 기반으로 재개한다. 반복 무진전/명시적 중단/권한 거부/실제 사용자 판단은 실행 종료 또는 대기로 구분한다. 일반 실패를 성공으로 치환하지 않고 진행을 위임한 채 조용히 멈추지 않는다. 자동 재개가 부작용을 반복하거나 한도/인간 승인 정책을 우회하지 않도록 한다. Provider의 실제 완수 판별 계약은 P1에서 검증하며 단순 Turn 완료 이벤트나 모델의 성공 문구만으로 외부 결과를 보장할 수 없다.

### Thread 작업 공간 수명주기와 용량 (F2, F4, F5, N1~N4)

- **입력·출력:** Worker 설정의 전용 루트, 작업 공간 총용량 한도, 비활성 보존 기간 및 안전 여유 공간. 보존된 작업 파일 여부를 Thread 상태로 표시하며 Workspace는 외부에서 별도의 관리 대상으로 노출하지 않는다.
- **상태와 권한:** 실제 가용 공간과 작업 폴더 사용량을 확인하여 필요 시 비활성 정책 대상 폴더를 정리한다. 실행·재개·복구·대기 중이거나 보존 지정된 폴더는 상태 잠금과 lease로 정리 경쟁을 방지한다. 삭제는 Thread 소유 디렉터리와 관리하는 worktree에 한정하고 원본 프로젝트·Provider 세션·symlink/junction이 가리키는 외부 경로는 삭제하지 않는다. 운영자 CLI는 Thread 단위 보존 지정과 정리를 제공하며 작업 폴더 정리와 대화/결과 기록 보존을 분리한다.
- **실패 시 동작:** 공간 확보 실패·용량 초과·작업 폴더 소실 시 가능한 안전한 복구를 우선하고 실제 진행 불가이면 이유 및 다음 조치를 이벤트로 전달한다. 정책으로 정리한 스레드는 파일이 보존되지 않았음을 명확히 반환하며 기존 폴더가 그대로 복원된 것으로 처리하지 않는다. 정책 기본값과 용량 측정 및 실행 중 한도 적용은 P1/P4에서 검증한다.

### MCP, HTTP API와 운영자 CLI (F1~F6, F9, F11, N3, N5)

- **입력·출력:** 표준 MCP Streamable HTTP와 인증된 HTTP API로 동일한 애플리케이션 서비스를 노출한다. CLI는 운영자 설정·Worker 등록·Thread 보존/정리·승인·조회 및 설치/서비스/진단을 수행한다. 특정 클라이언트 이름이나 승인 형태가 공통 API에 강제되지 않는다. 조회는 상태 명확화·페이지 제한·안정적 커서를 적용한다.

| MCP 도구 | 계약 |
| --- | --- |
| list_workers | 이름·설명·접속 상태·Provider/모델/추론 옵션·기능·실행 가능 여부 |
| list_threads | Worker/상태/검색어 필터 및 페이지네이션 |
| start_thread | Worker/Provider/프롬프트와 선택적 model/reasoning_effort, 중복 방지용 요청 ID. 직접 실행 권한이 있으면 비동기 접수 후 중앙 Thread ID 및 상태 반환 |
| read_thread | Thread ID, 선택적 이벤트 커서/limit. 최신 상태·결과·질문/승인 요청과 대화·실행 이벤트 증분 조회. 작업 파일 보존 여부는 Thread 상태로 표시 |
| resume_thread | 기존 Thread ID, 프롬프트, 선택적 지원 실행 설정과 요청 ID. 보존된 환경·대화에서 새 Turn 시작, 폴더 정리 상태는 명시 |
| steer_thread | 실행 중인 Thread/예상 Turn ID에 추가 지시. Provider 지원 필요 |
| interrupt_thread | 실행 중인 Thread/예상 Turn ID의 실행만 중단 요청 |
| answer_question | 정확한 Thread/Turn/request ID에 질문 답변. 실제 사용자 승인과 구분 |

실행 권한이 제한된 클라이언트용 별도의 비실행 초안 생성·조회 도구(`create_thread_draft`, `read_thread_draft`)를 제공한다. 초안은 ID와 인증된 검토 링크를 반환하며, 실행은 운영자만 별도 승인 동작으로 한 번 제출한다. 승인 또는 실행 의사를 추측하지 않는다. 기존 Thread 후속 실행에도 같은 검토 경로를 적용할 수 있도록 계약을 구성한다. 직접 실행 가능한 클라이언트는 초안을 거치지 않는다. 초기 구현에서 실제 클라이언트 권한 요구를 P1/P6에서 확인한다.

- **상태와 권한:** 단일 운영자 환경의 인증된 접근, Worker별 등록 자격 증명과 운영자/일반 클라이언트 동작을 구분하며 복잡한 다중테넌트 ACL을 구현하지 않는다. 운영자 CLI와 모바일 사용에 적합한 최소 승인 페이지는 서버에 내장한다(별도 프론트엔드 앱 없음). 정확한 실행 대상, 내용, 요청 상태를 표시하고, 사용자 승인 대상은 명시적 결정 후 처리한다. MCP 클라이언트의 자체 정책 및 Provider/OS 권한은 준수한다.
- **실패 시 동작:** 입력 검증, 미지원 기능, 오프라인, 진행 불가 상태를 기계 판독 가능한 오류 및 메시지로 반환한다. HTTP 요청/클라이언트 세션 단절은 접수 완료한 실행을 취소하지 않는다.

### 이벤트와 통지 (F4~F6, F8, N1, N2, N3, N5)

- **입력·출력:** Worker/Provider의 상태, 메시지·도구·진행·로그·결과·오류·질문/승인·업데이트 이벤트를 안정적인 공통 이벤트 형식으로 저장하고 필요한 Provider 고유 데이터는 구분하여 전달한다. Thread ID, Turn/요청 ID, 단조 증가 커서, 원천 ID, 시각, 유형, 제한된 payload 포함. `turn.completed`와 별도로 실제 위임 결과 완료·차단·실패를 표현한다. 예: `thread.completed`, `thread.blocked`, `thread.failed`, `thread.input_required`, `thread.approval_required`, `worker.update_failed`. 완료 이벤트는 해당 실행 결과이며 Thread를 닫지 않는다.
- **상태와 권한:** 이벤트 로그는 SQLite에 영속화하며 알림은 서명된 HTTPS Webhook 및 커서 기반 읽기를 제공한다. 수신자는 메시지 ID, 중복 방지, replay 방지, 이벤트 발생 시점 검증 가능. Webhook은 상태 보고이며 실행 권한이 아니다. 로그·이벤트에 불필요한 사적 데이터/인증 정보/숨은 추론 전문을 노출하지 않는다. 크기 및 보존 기간 설정, 제한적 결과물 참조; 정책상 실제 필요한 경우에만 사용자 대기.
- **실패 시 동작:** durable outbox와 전송 결과 추적, 백오프 및 재시도, 수신 측 중복 방지, 전달 실패 상태 명시. Worker 연결이 끊긴 동안 미전송 이벤트 보존 및 순서 복구. 이미 해소된 입력·승인 요청과 다른 Turn의 응답은 실행하지 않는다. Webhook 대상 설정은 운영자 검증, 제한·타임아웃·서명 확인과 반복 실패 관리.

### Provider 어댑터 (F3~F6, F10, F11, N1, N5)

- **입력·출력:** 공통 인터페이스는 Provider 가용성/모델·capability 조회, Thread 시작/읽기/재개, Turn 시작/지시/중단, 이벤트 스트림, 필요 시 질문과 승인 응답을 포함한다. Provider 세션 ID와 불투명한 고유 옵션/오류를 중앙 모델과 분리한다. 지원하지 않는 기능을 거짓으로 에뮬레이션하지 않는다.
- **Codex:** [공식 App Server 문서](https://developers.openai.com/codex/app-server) 및 [프로토콜 소스](https://github.com/openai/codex/tree/main/codex-rs/app-server-protocol)를 사용한다. 로컬 stdio를 사용하며 초기화, `model/list`, `thread/start`, `thread/resume`, `thread/read`, `thread/list`, `turn/start`, `turn/steer`, `turn/interrupt`, 각종 item/turn 알림과 server 요청 등을 우선 재사용한다. 버전에 따른 실제 필드·지원 기능과 `thread/goal/*` 등을 검증한다. 네이티브 인증/권한/샌드박스/로그인 상태를 보존한다.
- **Claude Code (후속):** [공식 로컬 Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview), [세션 API](https://code.claude.com/docs/en/agent-sdk/sessions), [CLI reference](https://code.claude.com/docs/en/cli-reference)를 우선 확인한다. 공식 SDK/CLI의 세션 resume, 스트리밍, 모델, permission callback, 작업 중 제어 및 종료 기능을 검증해 재사용한다. Go 중심의 서버/Worker는 유지하되 공식 SDK가 제공되는 언어의 경량 Provider 어댑터 프로세스가 더 적절하면 채택한다. 해당 Worker에서 필요한 런타임·사용권한·의존성은 선택적으로 설치한다. Codex 전용 추론/goal mode를 Claude 공통 요구로 강제하지 않는다.
- **상태와 권한:** 로컬 세션/auth/workspace는 실제 Provider가 관리한다. 로그인 정보·계정 토큰을 중앙으로 전송하지 않는다. 운영자가 명시적으로 선택한 기존 세션을 검토하고 Provider 세션과 실제 경로를 손상하지 않은 채 Thread별 독립 작업 공간을 보장할 수 있는 경우에만 등록한다.
- **실패 시 동작:** 버전/권한/중복 실행/미지원 기능마다 관찰 가능한 결과를 반환하고 재연결/재개는 Provider 문서 계약 내에서 수행한다. 동일한 모호한 요청을 반복하지 않는다.

### 배포 릴리스와 Worker 업데이트 (F7, F8, N2~N4, N6)

- **입력·출력:** 한 버전의 서버 이미지와 Worker OS/arch 바이너리, 무결성과 서명이 포함된 릴리스 메타데이터를 함께 게시한다. 서버 배포는 권장 Worker 버전 및 서로 지원하는 프로토콜 범위를 광고한다. Worker는 해당 서버와 호환되는 아티팩트를 확인하고 자동 업데이트한다.
- **상태와 권한:** 현재 실행/미해결 질문·승인이 없는 안전한 시점에 Worker가 신규 실행을 일시 차단하고 릴리스를 검증한다. 로컬 상태·사용자 설정·Workspace 유지. OS별 실행 파일 교체/서비스 재시작이 가능하도록 별도 최소 updater/bootstrap 연동을 검토. 신뢰 루트와 서명 검증은 Worker에 내장/안전하게 구성; 서명되지 않은 변경 또는 악의적 다운그레이드 차단. 롤백은 이전 검증된 로컬 버전에 한정한다.
- **실패 시 동작:** 새 바이너리 실행·상태 정상 확인 실패 시 이전 버전으로 롤백하고 실패 이벤트 보고, 재시도는 백오프. 오프라인 Worker는 복귀 시 검증. 호환 범위가 달라지면 기존 실행을 조용히 종료하지 않으며 관리 가능한 상태·오류를 알린다. Provider 자체의 업데이트는 Strandock Worker 자동 업데이트와 분리한다.

### 아티팩트 (F9, N3)

- **입력·출력:** 선택된 Thread에 필요한 파일 첨부/명시 산출물 조회·다운로드. 파일 크기·전체 저장량·보존 제한, 안전한 상대 경로와 접근 검증. 기본 서버 데이터 볼륨 또는 스트리밍으로 처리하고 외부 스토리지 의존성을 추가하지 않는다.
- **상태와 권한:** 사용자/클라이언트가 Thread ID로 지정한 파일만 전송, 서버 인증과 Thread 전용 작업 공간 경계 적용. symlink/junction 등 경로 이탈을 Worker에서 검증.
- **실패 시 동작:** 파일 전송 중단/용량 제한/권한 불일치를 명시하고 불완전 파일을 완성 결과로 노출하지 않는다. MVP 범위는 P1/P8에서 확인.

## 기술 선택과 중요한 결정

<!-- 바꾸기 어려운 선택의 이유·대안·제약과 관련 요구사항을 기록한다. -->

### Go 1.27, 표준 HTTP·공식 MCP SDK, WebSocket
- **선택:** [Go 1.27](https://go.dev/blog/go1.27), 표준 net/http, [공식 Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk), Go WebSocket 라이브러리([coder/websocket](https://github.com/coder/websocket) 후보). 버전은 구현 시 호환 최신 안정 패치로 고정한다.
- **이유·대안:** Windows/Linux/arm64 단일 바이너리, 낮은 실행 의존성, 비동기 연결/상태 관리, 테스트/배포 단순화. WASM/JS/Rust 등 런타임이나 불필요한 재구현 대신 요구에 적합한 구현을 선택한다.
- **상태·근거:** Go 및 기본 전송/공식 MCP SDK 확정. SDK 버전과 클라이언트 호환성은 P1.
- **관련 요구:** F1~F8, N2~N6

### SQLite
- **선택:** Server/Worker 런타임 데이터는 SQLite WAL 기반 영속 저장. Worker 로컬 경량 저장은 구현 시 결정. Go 드라이버는 크로스빌드 호환 pure Go 후보부터 검증한다.
- **이유·대안:** 하나의 중앙 서버가 DB 접근과 트랜잭션을 소유하는 소규모 자체 호스팅이므로 별도 PostgreSQL 서비스가 필요한 요구가 없다. WAL·트랜잭션·인덱스·백업/마이그레이션으로 상태/큐/이벤트를 관리한다. 네트워크 공유 DB나 다중 Server 쓰기는 전제하지 않는다.
- **상태·근거:** SQLite 확정, 세부 드라이버/마이그레이션 방식 P1/P2.
- **관련 요구:** F1~F8, N2, N4, N6

### 단일 운영 제품 및 최소 UI
- **선택:** 단일 Go 서버 컨테이너 및 Go CLI/Worker, 인증된 최소 승인 페이지는 같은 서버에서 제공. 일반 MCP/HTTP 클라이언트를 기본 사용자 인터페이스로 삼는다.
- **이유·대안:** 별도 웹 대시보드·프론트엔드 런타임·DB 서버·메시지 브로커·다중테넌트 시스템을 운영할 필요가 없다. 직접 실행이 제한된 클라이언트도 소유자 승인으로 진행할 수 있다.
- **상태·근거:** 확정. 인증/승인 UX와 TLS 배포 예제 P1, P2/P6.
- **관련 요구:** F1~F8, N3~N5

## 실행 환경

<!-- 지원 플랫폼과 런타임, 의존성 및 실행 조건을 설명한다. -->

서버는 Linux 컨테이너 amd64/arm64, 로컬 SQLite 전용 데이터 볼륨과 외부 TLS 종료 또는 직접 TLS를 사용한다. Worker는 Windows amd64 및 Linux amd64/arm64(WSL 포함)를 우선 지원한다. Windows ARM64는 실제 Provider 및 CI 가능성 확인 후 지원 범위를 명시한다. Worker 자체는 별도 런타임 없이 실행되며 Provider는 기존의 공식 설치·로그인·실행 조건을 따른다. Windows 데스크톱 작업은 로그인한 사용자 세션의 기능과 서비스 실행 제약을 구분한다. Linux 역시 실제 Provider 권한과 환경 변수를 유지하며 루트 권한을 기본값으로 하지 않는다.

## 배포

<!-- 설치·설정·배포·이전과 복구 과정을 설명한다. -->

OCI 이미지·Compose 예제 및 OS/arch별 서명된 Worker 릴리스 제공. 서버 데이터 볼륨에 SQLite/아티팩트/설정을 저장하고 서버 인증 자격 증명과 운영자 등록을 구성한다. TLS 주소를 설정하고 Worker용 Windows PowerShell/Linux 셸 간편 설치 방법을 제공한다. 다운로드 전 OS/arch와 서버 호환 권장 버전을 식별하고 신뢰할 수 있는 릴리스 서명을 검증하여 사용자 권한의 설치 디렉터리에 배치한다. 초기 설정은 서버 주소·일회용 코드·이름·설명을 받아 등록부터 Provider 탐지, 자동 시작 설정, 접속 확인까지 이어지며 이미 설치된 설정과 로그인은 보존한다. 비대화형 설정 옵션 및 CLI 관리·진단·자동 시작 설치/제거를 제공한다. Linux systemd 사용자/서비스 등록 시 실제 부팅 자동 실행과 필요한 권한(사용자 서비스의 linger 포함)을 명확히 확인. Windows 로그인 예약 작업 또는 운영자가 선택한 부팅 서비스 형태를 사용한다. 서비스 계정, Provider 로그인, 파일 권한이 일치하도록 검증한다. 서버 백업은 SQLite의 일관된 백업·복원 방식으로, Worker 로컬 데이터/Workspace는 해당 사용자 데이터 경로를 보존한다. 자동 업데이트·롤백은 위 릴리스 계약에 따른다.

## 유지보수

<!-- 업데이트·호환성 및 외부 의존성 변경에 대응하는 방식을 설명한다. -->

Provider 버전별 capability와 호환성을 검증한다. Codex CLI가 제공하는 TypeScript/JSON Schema 생성과 공식 프로토콜 스키마를 참고해 Go 타입/검증을 유지한다. 서버와 Worker transport에 프로토콜 버전 협상, 릴리스 지원 범위, 명시적인 마이그레이션과 rollback 제약을 둔다. 자동 업데이트 실패 원인, 전달 지연, DB 용량, Worker 마지막 보고 시각을 관찰한다. 의존성 보안 패치, 테스트·Go 포맷터/린터, cross-build와 서명 릴리스를 CI에서 관리한다. 제품 내 관리 명령 예시는 실제 구현 확인 후 README에 추가한다.

## 검증 접근

<!-- 수용 기준 중 검증할 계약·위험과 필요한 환경을 설명한다. -->

### 계약 및 장애 경계
- **관련 요구:** F1~F6, N1~N3, N5, N6
- **확인 방법:** CLI 등록→MCP/HTTP thread 시작→이벤트→재개, 승인·초안의 비실행/일회 실행, 연결 재시도·서버 장애와 중복 command/event, 정확한 Turn 식별·불확실 결과 분류를 외부 경계에서 결정적으로 검증. 악성 경로/권한/위조 이벤트 거부, 독립 Thread 폴더 병렬 실행과 용량 정리·보존·정리 후 재개 경계 확인.
- **필요 환경:** 실제 SQLite와 in-process/loopback 통신, Provider 공식 계약을 모사한 최소 fake 및 실제 Codex 연동.

### 제품 설치·실운영
- **관련 요구:** F7~F8, N2~N6
- **확인 방법:** Docker 서버와 실제 Windows·Linux(arm64 포함) Worker 간편 설치·동시 등록, 자동 실행·기존 로그인, 스레드/결과 재개, 자동 업데이트·이전 버전 호환·롤백. 배포/업데이트 실패와 안전한 실행 보존 검증. 실제 MCP 클라이언트에서 직접 실행 또는 초안 승인 흐름과 이벤트 수신 검증.
- **필요 환경:** Windows/Linux 대상 장치, 새/이전 서버 릴리스, 정상/실패 테스트 릴리스, 인증된 Provider 접근 및 MCP 클라이언트.

### Provider 확장 및 파일 입출력
- **관련 요구:** F9~F11, N3, N5, N6
- **확인 방법:** 실제 Provider가 지원하는 세션 목록/재개·모델·질문·승인·이벤트를 확인하고 동일한 Thread/Turn 사용자 계약과 경로 안전성 검증. 파일 기능을 포함하는 경우 제한·무결성 확인.
- **필요 환경:** Codex 및 Claude 실제 권한이 있는 Worker, 테스트 Workspace. P1/P7/P8에서 가정을 해소한다.
