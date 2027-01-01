# 엔드포인트 사이의 호출 관계 내보내기

- 이슈: ai-workkit/ops-board#107. 읽는 쪽: ai-workkit/ontology#173의 링크 `calls`(질의 `impact`의 `callers`, `calling_services`)
- 앞 문서: `docs/design/tasks/ops-board-2.md`(입력, 키, 라우트 검사), `docs/design/v0.1.md`의 #24(전달 방법)
- `ops-board.endpoint_window.v1`은 바꾸지 않음. 같은 디렉터리에 파일이 하나 더 생김

## 호출 하나

부르는 엔드포인트(caller)와 불리는 엔드포인트(callee)의 짝. 아래 셋이 모두 있어야 한 건으로 셈.

1. 불리는 쪽의 SERVER span
2. 그 span의 부모인 CLIENT span
3. 그 CLIENT span의 조상 가운데 가장 가까운 SERVER span. 사이에 INTERNAL span 등이 있어도 거슬러 올라감

- 두 끝은 `sketch.Key`(`service`, `method`, `route`). 원시 경로 검사와 키 수 상한을 통과해 `endpoint_window`에 들어간 것만 씀
- 3의 SERVER span은 CLIENT span과 `service.name`이 같아야 함. 서비스가 달라지면 그 사이의 처리는 HTTP 요청 안에서 일어난 것이 아니거나(메시지 소비) 서버 span이 빠진 것이라, 더 위의 엔드포인트가 직접 불렀다고 적으면 틀린 선이 생김
- 부르는 쪽과 불리는 쪽이 같은 엔드포인트여도 그대로 냄
- 시간 창은 불리는 쪽 SERVER span의 종료 시각으로 정함. `endpoint_window`와 같은 기준
- 걸린 시간은 CLIENT span의 길이. 부르는 쪽이 기다린 시간이고 네트워크를 포함함. 불리는 쪽의 처리 시간은 `endpoint_window`에 있음

## 짝 맞추기

span은 종료 순서로 오고 서비스마다 따로 보내므로 짝이 다른 줄, 다른 파일, 다른 실행에 나뉨. 입력 파일은 회전되어 사라지고 이미 넣은 문서는 다시 해석하지 않으므로, 메모리가 아니라 집계 저장소에 잠시 남겨 맞춤.

- `collect`가 입력 파일을 모두 넣은 뒤 한 번 맞춤. 파일의 순서와 줄의 순서는 결과에 영향이 없음
- 남기는 값: trace ID, span ID, 부모 ID, 종류, 서비스, 키, 창, CLIENT span의 길이. 이름과 그 밖의 속성은 남기지 않음. ID는 내보내지 않음
- 기다리는 시간은 span이 저장소에 들어온 실행부터 2시간. 매시 실행이면 뒤따르는 실행 한두 번. 종료 시각으로 재지 않으므로 수집이 멈췄다가 밀린 파일을 한꺼번에 읽어도 먼저 맞춘 뒤에 지움
- 기다리는 동안은 `pending`, 지나면 `unmatched_client`나 `unmatched_caller`로 옮기고 span을 지움
- 이미 내보낸 창의 호출이 늦게 맞춰지면 그 줄의 `revision`이 오름
- 시각이 잘못됐거나 보관 기간 밖인 span(`BadTime`, `TooOld`, `TooNew`)은 남기지 않음. 그 아래의 호출은 짝을 못 찾은 것으로 셈

| 잘못된 입력 | 처리 |
|---|---|
| 부모를 따라가면 불리는 쪽 자신으로 돌아옴, 부모끼리 돎, CLIENT span 위로 64단계를 넘음 | 멈추고 `rejected_chain` |
| 같은 trace에 같은 span ID가 둘 | 먼저 들어온 것만 쓰고 뒤의 것은 `received_spans`에도 세지 않음. `collect` 요약의 `duplicate_spans`에 남음 |
| trace ID나 span ID가 비었거나, 부모 ID까지 셋 가운데 하나가 64바이트 초과 | 짝을 찾을 수 없음. 부모가 적힌 SERVER span이면 `rejected_callee` |

### 상한

| 항목 | 값 | 넘으면 |
|---|---|---|
| 창마다 짝의 수 | 5,000 [가정] | 처음 보는 짝을 버리고 `dropped_limit` |
| 창마다, 부르는 서비스마다 짝의 수 | 1,000 [가정] | 같음 |
| 기다리는 span의 수 | 2,000,000 [가정] | 새 span을 남기지 않음. SERVER span은 `dropped_limit`, 그 밖은 `collect` 요약의 `span_limit`에 세고 그 아래의 호출은 `unmatched_*`가 됨 |
| trace 하나에서 한 번에 읽는 span의 수 | 20,000 [가정] | 그 trace에서 기다리던 호출을 모두 `dropped_limit`. ID를 잘못 만들어 모든 요청이 한 trace가 된 경우에도 메모리가 늘지 않음 |

- 있던 짝은 상한에 닿은 뒤에도 계속 누적함

## 파일

- 이름은 `endpoint-calls.v1.<to>.jsonl`. `<to>`와 권한, 이름을 바꾸는 방식, 지우는 때는 `endpoint-window.v1`과 같음(`docs/design/v0.1.md` #24)
- 같은 실행이 두 파일을 차례로 씀. 호출 파일을 쓰지 못하면 종료 코드 1이고, 먼저 쓴 `endpoint-window.v1`은 그대로 쓸 수 있음. 두 파일의 `to`가 다를 수 있음

## 형식 `ops-board.endpoint_calls.v1`

- UTF-8 JSON Lines. 첫 줄은 머리글, 이어서 짝·창마다 한 줄. 모든 줄이 `\n`으로 끝남. 시각은 초 단위 RFC 3339, 항상 `Z`
- 필드 순서는 아래 표의 순서. HTML 이스케이프를 끔
- 필드를 더하거나 뜻을 바꾸면 `v2`로 올림

머리글:

| 필드 | 타입 | 뜻 |
|---|---|---|
| `type` | 문자열 | `header` |
| `schema` | 문자열 | `ops-board.endpoint_calls.v1` |
| `as_of` | 시각 | 내보낸 시각 |
| `from`, `to` | 시각 | 내보낸 범위 `[from, to)` |
| `relative_accuracy` | 숫자 | `p50_ms`의 상대 오차 |
| `count_basis` | 문자열 | `matched_server_spans`. 짝을 찾은 span을 센 값이고 샘플링을 보정하지 않음 |
| `duration_basis` | 문자열 | `client_span` |
| `rows` | 정수 | 뒤에 오는 줄 수. 잘린 파일을 가려냄 |
| `windows` | 배열 | 범위의 모든 시간. 시작 시각 순 |

`windows` 원소. `received_spans`는 `matched_calls`부터 `dropped_limit`까지의 합과 같음. SERVER span 하나는 한 칸에만 셈.

| 필드 | 뜻 | 빠진 호출 |
|---|---|---|
| `window_start`, `window_end` | 창의 시작과 끝 | |
| `received_spans` | 창에 들어온 SERVER span 수. 0이면 자료 없음이고 호출이 없었다는 뜻이 아님 | |
| `matched_calls` | 짝을 찾은 호출 수. 그 창의 줄에 적힌 `call_count`의 합과 같음 | |
| `no_parent` | 부모가 없음. 바깥에서 들어온 요청. 부르는 쪽에 계측이 없거나 trace를 잇지 않는 경우도 여기에 들어가고 구별하지 못함 | 모름 |
| `pending` | 짝이 될 span을 아직 기다림. 뒤의 파일에서 다른 칸으로 옮겨짐 | 있음 |
| `unmatched_client` | 부모가 적혀 있는데 2시간 안에 오지 않음 | 있음 |
| `unmatched_caller` | CLIENT span은 있는데 그 위의 span이 2시간 안에 오지 않음 | 있음 |
| `parent_not_client` | 부모가 CLIENT span이 아님. 한 프로세스 안에서 겹친 SERVER span이거나, 부르는 쪽이 CLIENT span을 만들지 않음 | 모름 |
| `caller_not_server` | CLIENT span 위에 같은 서비스의 SERVER span이 없음. 배치, 메시지 소비처럼 엔드포인트가 아닌 것이 부름 | 없음. 부른 쪽이 엔드포인트가 아님 |
| `rejected_callee` | 불리는 쪽의 서비스, 라우트, 메서드, ID를 쓸 수 없음. 원시 경로 포함 | 있음 |
| `rejected_caller` | 부르는 쪽의 서비스, 라우트, 메서드를 쓸 수 없음. 원시 경로 포함 | 있음 |
| `rejected_chain` | 부모를 따라가다 돌거나 64단계를 넘음 | 있음 |
| `dropped_limit` | 엔드포인트의 키 수 상한이나 위 「상한」에 걸림 | 있음 |

호출 줄:

| 필드 | 타입 | 뜻 |
|---|---|---|
| `type` | 문자열 | `call` |
| `caller` | 객체 | 부르는 엔드포인트. `service`, `method`, `route` |
| `callee` | 객체 | 불리는 엔드포인트. `service`, `method`, `route` |
| `window_start`, `window_end` | 시각 | 창의 시작과 끝 |
| `revision` | 정수 | 1 이상. 같은 짝·창에서 큰 값이 최신 |
| `call_count` | 정수 | 1 이상. 창이 1시간이라 시간당 호출 수와 같음 |
| `p50_ms` | 숫자 | CLIENT span 길이의 p50. 소수 셋째 자리로 반올림 |

- 순서: `window_start`, `caller`의 `service`, `method`, `route`, `callee`의 `service`, `method`, `route`의 바이트 순서
- 호출이 없던 짝은 줄을 만들지 않음. 0으로 채운 줄도 없음

### 읽는 쪽이 지킬 것

- 이름순으로 마지막 `endpoint-calls.v1.*.jsonl` 하나를 읽음. 점으로 시작하는 파일은 쓰는 중인 임시 파일
- 파일 전체를 거부하는 경우: 모르는 `schema`, 모르는 필드, 빠졌거나 `null`인 필드, `rows`와 실제 줄 수가 다름, 줄의 창이 머리글 `windows`에 없음, 같은 짝·창이 두 번 나옴, 창의 합이 맞지 않음
- 링크의 방향은 `caller` → `callee`. 끝의 객체 ID는 `endpoint:<service>/<method> <route>`로 `endpoint_window`와 같음
- `calls_per_h`는 `call_count`, `p50_ms`는 `p50_ms`. 창 여러 개의 p50을 평균 내지 않음. 같은 창이 다시 오면 `revision`이 큰 쪽을 씀
- 줄이 없는 것을 호출이 없다는 뜻으로 읽지 않음. 창 하나에 줄이 없다고 링크를 지우지 않음. 「빠진 호출」이 「있음」인 칸이 0보다 크거나 `received_spans`가 0이면 그 창의 목록은 완전하지 않음
- 고리(A → B → A)와 자기 자신으로 가는 줄이 있을 수 있음
- 부르는 쪽 요청이 더 늦게 끝나 다음 창에 들어가면, `to`가 같은 `endpoint_window` 파일에 그 엔드포인트가 아직 없을 수 있음

### 실제보다 적게 나오는 경우

- 샘플링하는 서비스: `call_count`는 받은 trace의 호출 수라 실제보다 적음. 보정하지 않음
- 서비스마다 샘플링을 따로 정하면 trace의 일부만 남아 `unmatched_*`가 늘어남. 부르는 쪽의 결정을 따르는 샘플링(`ParentBased`)이면 trace가 통째로 남거나 빠져 이 칸에 드러나지 않음
- 느린 요청만 남기는 tail 샘플링이면 `p50_ms`가 실제보다 높게 나옴
- 이 기능을 처음 켠 시각이 든 창은 그 뒤에 들어온 span만 셈. 그 전의 창은 `received_spans`가 0

## 골든 파일

- 입력 `export/testdata/calls-spans-1.jsonl`, `export/testdata/calls-spans-2.jsonl`. 출력 `export/testdata/endpoint-calls.v1.golden.jsonl`
- 조건: 첫 파일은 02:06, 둘째 파일은 04:10에 넣고 그때마다 짝을 맞춤. 출력은 04:10에 `From` 01:00, `To` 04:00, `Grace` 5분
- trace마다 경우 하나. 짝의 앞뒤가 바뀐 줄, 파일에 나뉜 짝(`revision` 2), 자기 호출, 사이에 낀 INTERNAL span, 그리고 `dropped_limit`을 뺀 모든 칸. 02시 창은 자료 없음
- 자동으로 고치는 플래그를 두지 않음. ontology가 읽는 형식이라 사람이 PR에서 고침

## 구현

| 파일 | 내용 |
|---|---|
| `sketch/schema_v4.sql` | `call_span`(기다리는 span), `call_window`(짝·창마다의 스케치), `call_stats`(창마다의 판정). `user_version` 3 → 4 |
| `sketch/calls.go` | 넣을 때의 판정, `MatchCalls`, `CallSnapshot` |
| `export/calls.go`, `export/files.go` | `WriteCalls`, `WriteCallsFile`, `CallsFileName`. `PruneFiles`가 두 파일을 모두 지움 |
| `cmd/opsboard/collect.go` | 넣기 → `endpoint-window.v1` → 짝 맞추기 → `endpoint-calls.v1` → 정리 |

- `pending`은 저장하지 않고 `received`에서 나머지를 빼서 냄. 합이 늘 맞고, 기다리는 행의 수와 같은지는 테스트로 봄
- 짝은 trace 2,000개씩 트랜잭션을 나눠 맞춤. 도중에 멈추면 다음 실행이 남은 것부터 맞춤
- 보관 기간이 지나 창을 지울 때 그 창의 기다리는 span도 지움
- 저장소를 읽기만 하는 명령(`serve` 등)은 `user_version`이 4여야 열림. 새 버전은 `collect`를 먼저 실행함. 옛 버전은 4단계 파일을 열지 못함

`collect`의 요약 JSON에 더한 것:

| 필드 | 뜻 |
|---|---|
| `calls_file` | 호출 파일의 이름 |
| `calls.matched`, `calls.unmatched` | 이번 실행이 짝을 찾은 호출, 기다리다 못 찾은 것으로 정한 호출 |
| `calls.rows`, `calls.incomplete_windows` | 파일의 줄 수, 자료가 없거나 빠진 호출이 있는 창의 수 |
| `files[].calls.duplicate_spans`, `bad_time`, `bad_id`, `span_limit` | 짝을 찾는 데 쓰지 못한 span. `bad_time`은 SERVER가 아닌 span만 셈 |

### 걸리는 시간

2027-01-02, arm64 노트북. span 26만 개(100 MiB, trace 5만 2천 개, 호출 5만 2천 건)를 빈 저장소에 한 번씩 넣어 잼.

| 항목 | 앞 버전 | 이 버전 |
|---|---|---|
| 처음 넣기 | 1.3초 | 3.2초 |
| 이미 넣은 것을 다시 읽기 | 0.09초 | 0.09초 |
| 짝 맞추기 | - | 2.7초 |
| 기다린 span 지우기 | - | 0.3초 |
| 저장소 파일 | 1 MiB 미만 | 30 MiB |

- 늘어난 크기는 거의 기다리는 span임. 상한 200만 개면 약 230 MiB. 지운 자리는 다시 쓰지만 파일은 줄지 않음

## 안전장치와 테스트

왼쪽을 하나씩 뺀 상태에서 오른쪽이 실패하는 것을 확인함.

| 안전장치 | 테스트 |
|---|---|
| 도는 부모, 64단계 상한, 서비스 경계, CLIENT 확인, 원시 경로, ID 검사 | `TestMatchCallsVerdicts`. 경우마다 span의 순서를 뒤집어 한 번 더 |
| 한 호출의 두 끝이 다른 실행에 나뉨 | `TestCollectWritesGoldenCalls`, `TestGoldenCallsExport` |
| 기다리는 시간, 밀린 파일 | `TestMatchCallsWaits`, `TestMatchCallsBacklog` |
| 짝의 수, 엔드포인트의 수, span의 수, trace 크기의 상한 | `TestMatchCallsLimits`, `TestMatchCallsEndpointLimit`, `TestIngestCallSpanLimit`, `TestMatchCallsTraceLimit` |
| 같은 ID가 둘 | `TestMatchCallsDuplicateSpanID` |
| CLIENT span의 길이, 창, `revision` | `TestMatchCallsP50IsClientDuration`, `TestMatchCallsWindowIsCalleeEnd`, `TestMatchCallsRevision` |
| 정리 | `TestPruneDropsWaitingCalls`, `TestPruneDropsOldCalls`, `TestPruneFilesRemovesOldCalls` |
| 호출 파일의 실패가 엔드포인트 집계를 막지 않음 | `TestCollectKeepsWindowExportWhenCallsFail` |

## 확인 못 하는 것

- [미확인] 실제 Collector의 출력. 합성 span으로만 확인함
- [미확인] 실제 짝의 수와 trace의 크기. 「상한」은 운영 자료로 다시 정함
- 서버 span을 여럿 지나 도는 trace(A → B → A인데 부모도 돎)는 선마다 옳아 보여 걸러지지 않음. 멈추지는 않음
- CLIENT span 없이 trace만 잇는 계측의 호출은 `parent_not_client`로 들어감. 이 칸이 크면 계측을 확인함
