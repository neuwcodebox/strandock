# Provider 계약 및 최초 통합 검증

## 실제 환경 확인

- Go 1.27.5 Linux에서 `go test ./...`, `go vet ./...`, `gofmt` 확인. 공식 MCP Go SDK의 클라이언트→HTTP 서버→WebSocket Worker 통합 테스트, 별도 subprocess를 구동하는 App Server JSON-RPC fixture를 사용했다.
- Codex CLI 0.172.0-alpha.2의 App Server 공식 JSON schema를 생성하고 시작/재개/중단/goal/질문 및 experimental background terminal 메서드를 대조했다. 별도 테스트 홈으로 실제 initialize, model/list(11개 모델), account/read가 응답했다. 인증이 없는 별도 테스트 홈은 작업 수행이 불가능했고 실제 thread/start는 실행 환경의 sandbox helper socket 제약으로 실패했다. 사용자의 기존 세션/인증 저장소는 변경하지 않았다. 이후 별도 설치한 Codex CLI 0.181.0-alpha.18의 공식 실험 스키마에서 프로젝트 신뢰 방지 필드를 확인하고, 인증 없는 테스트 홈에서 실제 `thread/start`를 실행해 첨부된 `.codex/config.toml`의 모델 override가 무시되는 것을 검증했다. 모델 Turn은 보내지 않았으며 저장된 rollout이 없는 세션의 실제 재개는 거부됐다. 구버전 0.172.0-alpha.2에는 해당 필드가 없으므로 실행을 차단한다.
- Linux의 실제 빌드된 CLI와 별도 Server/Worker 프로세스를 구동해 일회용 등록, supervisor, 32 슬롯, Provider 목록 조회를 확인했다(Codex 11개 모델·로그인 필요, Claude 5개 모델·준비 상태). 실제 사용자 권한으로 모델을 호출한 결과는 없다. Windows/ARM64 실제 Worker 서비스 및 Claude 구독/인증 환경은 이 검증 시 연결되어 있지 않았다.
- Claude 공식 SDK를 실제 설치하고 의존성·브리지 문법·초기화 및 5개 모델의 목록/계정 준비 조회를 확인했다. 작업 폴더 설정을 비활성화하고 strict MCP를 적용한 상태에서도 실제 probe 조회가 성공했다. 실제 모델 호출은 하지 않았다. 실행 권한이 있는 환경에서 실제 question/permission, resume, background 상태를 검증해야 한다.

## 자동 검증 범위

- `TestRemoteThreadLifecycle`: 공식 MCP 클라이언트, Worker 일회용 등록과 인증, 시작/조회/재개 및 파일 유지, 동시 작업 및 질문, 초안 전용 직접 실행 및 파일 접근 거부와 승인, 중복 요청, MCP의 실제 JSON 질문/응답·파일 첨부와 산출물 조회.
- `TestWorkerReconnectAfterServerStop`: 서버 중단/재기동 시 Worker 연결 복구 및 기존 요청 처리.
- `TestAppServerQuestionAndLateBackgroundCompletion`: 표준 JSON-RPC subprocess 질문 응답, Turn 완료 뒤 발생하는 터미널 종료까지 기다린 결과 완료. 첫 상태 조회 및 재조회 실패 시에도 감독을 유지한다.
- `TestInterruptAfterTurnCompletion`: Turn 종료 후 남은 작업 중단이 이전 성공 결과 또는 후속 실행으로 바뀌지 않는지 검증.
- `TestOfflineExpiryAndNotification`: 연결하지 않는 Worker의 만료·중복 만료 방지·Webhook outbox 상태.
- `TestAttachmentBoundary`, `TestWorkspaceRootCannotBeReplacedBySymlink`, `TestQueuedWorkspaceWorkSurvivesCleanup`, `TestUnreadableWorkspaceDoesNotBlockUnrelatedAdmission`, `TestDisappearingWorkspaceDoesNotFailSizeScan`, `TestSignedRelease`: 상대 경로/워크스페이스 경계/크기/서명/무결성 및 슬롯 대기 중인 재개·파일 조회가 있을 때 보존 기간/용량 정리로부터 폴더 보호, 읽을 수 없는 폴더나 사라진 파일이 다른 Thread 실행을 차단하지 않음을 검증.
- `TestServerRejectsDocumentedPlaceholderCredentials`, `TestPublicRegistrationBodyLimitsSlowReadersAndConcurrency`, `TestAuthenticatedRESTAndMCPBodyAdmission`, `TestSlowAuthenticatedResponseReleasesCredentialCapacity`, `TestReleaseDownloadLimitIsPerAuthenticatedWorker`, `TestWorkerWebSocketOutlivesOrdinaryHTTPWriteTimeout`, `TestRegistrationCodeFormatIsBounded`: 기본 예시·빈 자격 증명 거부, 공개 및 인증 요청의 본문 읽기·응답 쓰기 기한·동시성·크기, Worker별 릴리스 다운로드 한도, 장시간 WebSocket 연결의 독립 기한, 초안 전용 요청 적체가 관리자/조회 요청을 막지 않는지 및 등록 코드 형식 제한.
- `TestThreadSearchFiltersAndPagesBeforeMaterializing`, `TestLargeThreadEventPagesContinueFromLastReturnedCursor`, `TestThreadDeliverySummariesUseBoundedPages`: 검색·통지 조회 필터 제한과 페이지화, Unicode 검색 일관성, 기한이 도래한 통지 선택.
- `TestCentralCommandByteQuotasReserveEmergencyCapacity`: 중앙 Worker별/전체 명령 바이트 한도와 독립 긴급 제어 용량.
- `TestGracefulWorkerShutdownRecoversNativeExecution`, `TestUserExecutionCancellationDoesNotBecomeRestartRecovery`, `TestProviderExitReconcilesNativeSessionWithoutReplayingFiles`, `TestClaimedResumeDoesNotRecoverPreviousExecution`, `TestQueuedAttachmentStageResumesAfterCrash`, `TestPrestartAttachmentReplayRepairsOnlyExactPrefix`, `TestPrestartRepairDoesNotWriteThroughHardlink`, `TestExecutionInterruptBeforeNativeStartDoesNotSendPrompt`: Provider 프로세스 종료 후 동일 Native 세션/수정 파일을 보존하여 복구, 새로운 실행이 이전 결과를 오인하지 않음, 시작 전 중단 및 준비 도중 중단된 첨부 재개·하드링크 외부 파일 보호.
- `TestQueueQuotaDefersUnacceptedCommandsAndReservesControls`: Worker의 내구 대기열 개수·바이트 한도, 재시작 지속 및 중단 제어 분리, 초과 명령의 ACK 유예와 재수용.
- `TestDraftQuotasAndExpiry`, `TestWorkerEventRateOwnershipAndIndependentQuotas`, `TestWorkerStatusLimitsProtectPriorHeartbeatAndOtherWorkers`, `TestProgressQuotaPreservesTerminalOutcome`: 만료, 권한·저장용량·요청률 제한, Worker 상태 보고 상한과 이전 정상 상태 보호, 필수 결과 보존 검증.
- `TestArtifactResponseMustMatchIssuedCommand`, `TestOversizedControlCannotBlockOtherCommands`: 다른 Worker의 파일 응답 위조 방지, 과대 명령 차단 및 뒤따르는 명령의 정상 전달.
- `TestEventQuotaBackpressureDoesNotPreventInterrupt`, `TestEmergencyInterruptQueueIsBoundedAndCoalesces`, `TestInputControlSurvivesFullExecutionQueue`, `TestFollowupTurnRestoresRunningState`: 이벤트 및 실행 대기열 적체 중에도 중단·입력 제어 전달 및 오프라인 중복 중단 병합·한도, 후속 Turn의 running 상태·추가 지시 검증.
- `TestArtifactQuotaOfflineAndReclamation`, `TestArtifactResponseCapacityIsReservedUntilDurableAndBackpressureStopsDispatch`, `TestArtifactWaitsDuringBackpressureButInterruptStillRuns`, `TestRestartOnlyReplaysSafeControls`, `TestRestartDoesNotReadArtifactAgainWhenResponseIsDurable`, `TestCommandAcknowledgementsReclaimRecords`: 오프라인 파일 요청 거부, 응답 크기 예약·ACK 이후 예약 유지·중복 데이터 방지·보존 만료·역압 시 파일 조회 유예와 중단 제어 보존, 명령 ACK 이후 회수/중복 ACK.
- `TestBackgroundIntervalsAcrossFollowup`, `TestRecoveredBackgroundOwnershipCanBeInterrupted`, `TestModelResumeAcceptsProviderResolvedID`: 후속 배경 작업의 상태 재게시, 복구한 Native Turn에서 명시적 소유 작업만 중단, 실제 모델 ID로 재개.
- `TestInterruptFailureRequiresTerminalConfirmation`, `TestBlockedGoalKeepsBackgroundSupervised`, `TestCompletedChildTurnKeepsBackgroundSupervised`, `TestExecutionInterruptStopsDescendantBackground`, `TestLateCommandFailureRequiresReconciliation`, `TestRetainedServiceDoesNotMaskRequiredFailure`, `TestAcceptedInterruptBeforeRecoveredTurnIsApplied`, `TestRecoveredNewNativeTurnIsAnnouncedBeforeQuestion`, `TestLateChildTurnFailuresRequireReconciliation`, `TestRecoveredChildHistoryRestoresGrandchildSupervision`, `TestTrustGuardRequiredBeforeOpeningNativeProcess`, `bridge.test.mjs`: 지원되지 않는 프로젝트 신뢰 방지 계약을 거부하고, 최종 보고 후 실패한 명령·하위 Turn을 재검증하고 누락된 통지 및 중첩된 하위 실행을 조회로 복구하고 재귀 감독을 유지한다. Native 중단 실패를 숨기지 않고, 차단된 goal이나 하위 에이전트의 배경 작업이 남으면 감독을 유지하고 실행 단위 중단 시 해당 작업도 중단한다. Claude 후속 Turn을 명시적으로 시작 상태로 전환하며 중단 시 대기 중 추가 지시를 폐기한다. 도구 보류 후 기존 배경 작업도 계속 감독한다. 지속 서비스가 남은 동안에도 접수된 지시를 먼저 실행하고 필요한 실패 재검증을 수행한다. 실제 SDK 배경 작업 상태 계약으로 뒤늦은 실패를 재검증하며 반복 실패를 성공으로 보고하지 않는다. `TestRetainedBackgroundFailureNotifiesWithoutRewritingOutcome`은 서비스 준비 보고 이후 실패 이벤트와 통지를 검증한다.
- `TestNativeInputDefaultsToOwnerAndBindsExactAnswers`, `TestOfficialApprovalSchemasRestrictOneTimeGrants`, `TestPendingQuestionsBounded`, `TestQuestionQuotaUsesAuthoritativeIdentityBeforeJournaling`, `TestQuestionNormalizationMatchesMaterializedLimit`, `TestMaterializedQuestionsCountTowardWorkerStorage`: 모델 입력의 운영자 검토, 공식 응답 스키마, 질문/파생 상태 용량 한도와 초안 자격 증명의 후속 응답 금지를 검증.
- 임시 키로 서명한 Linux v0.1.1 바이너리를 별도 서버에서 배포해 v0.1.0 Worker 자동 갱신 및 실 heartbeat 성공을 확인했다. 이어서 실패하도록 만든 임시 v0.1.2 아티팩트를 서명·배포하고, v0.1.1로 롤백되어 이전 서명 실행 파일의 활성 포인터가 복원됨을 확인했다. 실제 운영 키·서버는 변경하지 않았다.
- CI: Linux/Windows 실제 러너의 테스트, Linux amd64/arm64·Windows amd64 cross-build, Claude 브리지 문법과 의존성, Docker 이미지 준비 상태. 최초 Windows CI의 포맷 확인은 checkout의 CRLF 차이로 실패하여 Go 파일의 LF를 명시했고, 이후 CI 7개 작업(Windows 및 Linux 테스트, 3개 cross-build, Claude 브리지, Docker readiness)이 모두 통과했다. 추가로 Linux race detector와 로컬 OS 잠금 및 복구 시 파일 보존 테스트를 진행했다.

## 출시 전 확인 항목

실제 로그인된 Provider의 무인 실행·결과·질문·복구·후속 Turn 및 운영체제 자동 시작/업데이트/롤백, 실제 Webhook 수신 및 실제 위임용 MCP 클라이언트 연결은 출시 전에 P6에서 확인한다. 모델의 구조화된 검증 보고서는 remote agent의 검증 결과이며 서버가 외부 사실을 독립적으로 확인했다는 의미는 아니다. 장기간 남기는 background 작업은 실제 실행 상태를 보존하며, 초기 버전은 해당 처리 종료 후 같은 Thread를 재개한다.

기존 외부 세션의 임의 등록은 독립 Workspace를 보장할 수 있는 공식 세션 이전 기능이 확인될 때 도입한다.
