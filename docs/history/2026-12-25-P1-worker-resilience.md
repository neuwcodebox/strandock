# Worker 상시 실행, 질문·병렬 처리 및 Provider 생명주기

- **관련 요구·단계:** F1, F3~F8, N1~N6, P1~P6
- **결정:** Worker는 서버 미가동 중에도 종료하지 않고 재연결한다. 넉넉한 동시 실행 용량을 계획하고 Worker별 모델·effort 기본값을 지원한다. Server/Worker와 개별 Provider/Thread의 장애 경계를 분리한다. 실행 중 질문·응답을 정확한 ID로 전달하고 다른 Thread를 차단하지 않는다. Provider Turn 종료, 남은 백그라운드·하위 에이전트·goal 후속 실행, 실제 위임 목적 완료를 구분하고 필요 시 명시적으로 잔여 실행을 제어한다.
- **이유:** 일시 접속 장애, 질문과 개별 작업 실패 또는 Turn 종료로 상시 서비스 및 다른 작업이 중단되거나 잘못된 완료 알림이 발생하면 무인 위임 목적을 달성하지 못한다. 의도적으로 유지하는 서비스와 종료를 기다려야 할 백그라운드 작업도 구별한다.
- **근거:** 2026-12-25 프로젝트 보강 논의, [Codex App Server](https://developers.openai.com/codex/app-server), [rejoining a running thread](https://github.com/openai/codex/blob/main/codex-rs/app-server/README.md#rejoining-a-running-thread), [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/typescript) 및 [Claude agent view](https://code.claude.com/docs/en/agent-view). 실제 설치 버전의 기능과 상태 계약은 P1/P4/P6 및 Claude P7에서 검증한다.
