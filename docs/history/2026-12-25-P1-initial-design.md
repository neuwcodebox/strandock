# 초기 설계 결정

- **관련 요구·단계:** F1~F11, N1~N6, P1~P8
- **결정:** Strandock은 범용 MCP/HTTP/CLI 기반 자체 호스팅 분산 에이전트 플랫폼으로 설계한다. Worker·Workspace·Thread·Turn과 Provider를 구분한다. Codex App Server가 첫 Provider이고 Claude Code/공식 Agent SDK가 다음 확장 대상이다. Workspace는 시작 시 선택 사항이며 미지정 시 Thread 전용 임시 경로를 만든다. Go, SQLite WAL, 공식 Go MCP SDK, outbound WebSocket, 단일 서버 Docker 배포와 Worker 자동 시작·서명 자동 업데이트를 선택했다.
- **이유:** 핵심은 시킨 작업이 사소한 장애로 멈추지 않고 실제 결과로 돌아오는 것. 명령의 내구성·안전한 복구·완료/차단 이벤트 전달을 기본으로 제공한다. 단일 운영자 서버에 별도 PostgreSQL과 웹 대시보드가 필요한 요구가 없고, Windows/Linux Worker를 네이티브 실행 파일로 운영하기 쉽다. 직접 실행이 허용되지 않는 MCP 클라이언트도 사용할 수 있도록 비실행 초안과 인증된 최소 승인 페이지를 지원하되 정상 직접 실행에는 추가 상시 수동 승인을 강제하지 않는다. 기본 파일 전달과 기존 세션 등록은 비용이 적절한 경우 지원한다.
- **근거:** 2026-12-24~25 프로젝트 계획 논의. [Codex App Server](https://developers.openai.com/codex/app-server), [Claude Code Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview), [공식 Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk). 합의된 설계이며 실제 동작·호환성은 P1 이후 검증한다.
