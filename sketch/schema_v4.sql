-- 호출의 짝을 기다리는 span. kind는 0 그 밖, 1 SERVER, 2 CLIENT
-- waiting은 0 기다리지 않음, 1 부모를 기다림, 2 CLIENT span 위를 기다림
CREATE TABLE call_span (
  trace_id     TEXT    NOT NULL,
  span_id      TEXT    NOT NULL,
  parent_id    TEXT    NOT NULL,
  kind         INTEGER NOT NULL CHECK (kind BETWEEN 0 AND 2),
  service      TEXT    NOT NULL,
  method       TEXT    NOT NULL,
  route        TEXT    NOT NULL,
  key_limit    INTEGER NOT NULL CHECK (key_limit IN (0, 1)),
  window_start INTEGER NOT NULL CHECK (window_start % 3600 = 0),
  duration_ns  INTEGER NOT NULL CHECK (duration_ns >= 0),
  waiting      INTEGER NOT NULL CHECK (waiting BETWEEN 0 AND 2),
  received_at  INTEGER NOT NULL,
  PRIMARY KEY (trace_id, span_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX call_span_waiting ON call_span (trace_id) WHERE waiting > 0;

CREATE TABLE call_window (
  window_start   INTEGER NOT NULL CHECK (window_start % 3600 = 0),
  caller_service TEXT    NOT NULL,
  caller_method  TEXT    NOT NULL,
  caller_route   TEXT    NOT NULL,
  callee_service TEXT    NOT NULL,
  callee_method  TEXT    NOT NULL,
  callee_route   TEXT    NOT NULL,
  call_count     INTEGER NOT NULL CHECK (call_count > 0),
  revision       INTEGER NOT NULL CHECK (revision > 0),
  sketch         BLOB    NOT NULL,
  PRIMARY KEY (window_start, caller_service, caller_method, caller_route, callee_service, callee_method, callee_route)
) STRICT, WITHOUT ROWID;

-- received에서 나머지를 뺀 것이 아직 기다리는 수다
CREATE TABLE call_stats (
  window_start      INTEGER PRIMARY KEY CHECK (window_start % 3600 = 0),
  received          INTEGER NOT NULL,
  matched           INTEGER NOT NULL,
  no_parent         INTEGER NOT NULL,
  unmatched_client  INTEGER NOT NULL,
  unmatched_caller  INTEGER NOT NULL,
  parent_not_client INTEGER NOT NULL,
  caller_not_server INTEGER NOT NULL,
  rejected_callee   INTEGER NOT NULL,
  rejected_caller   INTEGER NOT NULL,
  rejected_chain    INTEGER NOT NULL,
  dropped_limit     INTEGER NOT NULL,
  CHECK (received >= matched + no_parent + unmatched_client + unmatched_caller + parent_not_client
    + caller_not_server + rejected_callee + rejected_caller + rejected_chain + dropped_limit)
) STRICT;
