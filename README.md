# Strandock

Strandock은 여러 PC와 서버의 AI 에이전트에 작업을 위임하고 지속적인 대화 스레드를 관리하는 자체 호스팅 분산 실행 플랫폼입니다. 작업을 맡긴 뒤에는 진행 상황을 계속 챙기지 않아도 결과를 받을 수 있는 것을 목표로 합니다.

## 주요 기능

- 중앙 서버에 Windows·Linux Worker를 등록하고 사용 가능한 실행 환경을 탐색
- MCP와 CLI에서 원하는 Worker·Provider·Workspace를 선택해 Thread 시작 및 재개
- 장시간 실행, 상태·이벤트 조회, 질문·승인 처리, 연결 복구
- Worker의 자동 시작 및 호환 버전 자동 업데이트
- Codex App Server 연동을 시작으로 다른 에이전트 Provider로 확장

## 현재 상태

설계 및 개발 계획 단계입니다. 실행 가능한 릴리스나 설치 명령은 아직 제공하지 않습니다.

## 문서

- [요구사항](docs/SPEC.md)
- [기술 설계](docs/TECH.md)
- [개발 계획](docs/PLAN.md)
