package sketch

// 엔드포인트 사이의 호출을 span의 부모 관계로 찾아 누적한다. 계약은 docs/design/tasks/ops-board-107.md에 있다.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/DataDog/sketches-go/ddsketch"

	"github.com/ai-workkit/ops-board/internal/otlp"
)

const (
	maxIDBytes = 64
	// maxCallChain은 CLIENT span에서 거슬러 올라가는 단계의 상한이다. 부모가 도는 trace도 여기서 멈춘다.
	maxCallChain = 64
	// matchBatch는 트랜잭션 하나에서 맞추는 trace 수다.
	matchBatch = 2000
)

// call_span.kind
const (
	kindOther = iota
	kindServer
	kindClient
)

// call_span.waiting
const (
	waitNone = iota
	waitClient
	waitCaller
)

// keyState는 SERVER span의 키를 쓸 수 있는지다.
type keyState int

const (
	keyOK keyState = iota
	keyRejected
	keyLimited
)

// CallReport는 IngestOTLP 한 번에서 호출의 짝을 찾는 데 쓰지 못한 span의 수다.
type CallReport struct {
	DuplicateSpans int64 // 앞선 호출에서 이미 남긴 span
	BadTime        int64 // SERVER가 아닌 span 가운데 시각이 잘못됐거나 보관 기간 밖인 것
	BadID          int64
	SpanLimit      int64
}

// MatchReport는 MatchCalls 한 번의 결과다.
type MatchReport struct {
	Matched   int64
	Unmatched int64 // 기다리는 시간이 지나 짝을 못 찾은 것으로 정한 호출
}

// CallKey는 호출 하나의 두 끝이다.
type CallKey struct{ Caller, Callee Key }

// CallWindow는 시간 창 하나의 짝별 집계다.
type CallWindow struct {
	CallKey
	Start    time.Time
	Calls    int64
	P50      float64 // ms, 반올림 전. CLIENT span의 길이
	Revision int64
}

// CallStats는 시간 창 하나에 들어온 SERVER span의 판정이다. Received는 나머지의 합이다.
type CallStats struct {
	Start                                         time.Time
	Received, Matched, NoParent, Pending          int64
	UnmatchedClient, UnmatchedCaller              int64
	ParentNotClient, CallerNotServer              int64
	RejectedCallee, RejectedCaller, RejectedChain int64
	DroppedLimit                                  int64
}

func (st CallStats) decided() int64 {
	return st.Matched + st.NoParent + st.UnmatchedClient + st.UnmatchedCaller + st.ParentNotClient +
		st.CallerNotServer + st.RejectedCallee + st.RejectedCaller + st.RejectedChain + st.DroppedLimit
}

// CallSnapshot은 범위의 판정과 짝별 집계다.
type CallSnapshot struct {
	RelativeAccuracy float64
	Stats            []CallStats  // 범위의 모든 시간
	Calls            []CallWindow // 시작, 부르는 쪽, 불리는 쪽의 바이트 순서
}

// callIngest는 IngestOTLP 한 번이 남기는 span의 상태다.
type callIngest struct {
	insert *sql.Stmt
	stored int // call_span의 행 수
	stats  map[int64]*CallStats
}

func callStats(m map[int64]*CallStats, window int64) *CallStats {
	st := m[window]
	if st == nil {
		st = &CallStats{}
		m[window] = st
	}
	return st
}

func usableIDs(sp otlp.Span) bool {
	return sp.TraceID != "" && sp.SpanID != "" &&
		len(sp.TraceID) <= maxIDBytes && len(sp.SpanID) <= maxIDBytes && len(sp.ParentSpanID) <= maxIDBytes
}

// callServer는 시간 창이 정해진 SERVER span을 센다. 짝이 있을 수 있으면 MatchCalls가 마저 판정한다.
func (in *ingest) callServer(ctx context.Context, service string, sp otlp.Span, key Key, state keyState, start, end int64) error {
	usable, waiting := usableIDs(sp), waitNone
	var verdict func(*CallStats)
	switch {
	case sp.ParentSpanID == "":
		verdict = func(st *CallStats) { st.NoParent++ }
	case state == keyRejected || !usable:
		verdict = func(st *CallStats) { st.RejectedCallee++ }
	case state == keyLimited:
		verdict = func(st *CallStats) { st.DroppedLimit++ }
	default:
		waiting = waitClient
	}
	if usable {
		stored, duplicate, err := in.storeCallSpan(ctx, service, sp, kindServer, key, state, start, end, waiting)
		if err != nil || duplicate {
			return err
		}
		if !stored && waiting != waitNone {
			verdict = func(st *CallStats) { st.DroppedLimit++ }
		}
	} else {
		in.report.Calls.BadID++
	}
	st := callStats(in.calls.stats, windowOf(end))
	st.Received++
	if verdict != nil {
		verdict(st)
	}
	return nil
}

// callNode는 SERVER가 아닌 span을 부모를 따라갈 때 쓰도록 남긴다.
func (in *ingest) callNode(ctx context.Context, service string, sp otlp.Span) error {
	start, end, ok := sp.Times()
	if ended := time.Unix(0, end); !ok || ended.Before(in.now.Add(-in.s.cfg.Retention)) || ended.After(in.now.Add(in.s.cfg.FutureSkew)) {
		in.report.Calls.BadTime++
		return nil
	}
	if !usableIDs(sp) {
		in.report.Calls.BadID++
		return nil
	}
	kind := kindOther
	if sp.IsKind(3, "SPAN_KIND_CLIENT") {
		kind = kindClient
	}
	_, _, err := in.storeCallSpan(ctx, service, sp, kind, Key{}, keyOK, start, end, waitNone)
	return err
}

func windowOf(end int64) int64 { return time.Unix(0, end).UTC().Truncate(time.Hour).Unix() }

func (in *ingest) storeCallSpan(ctx context.Context, service string, sp otlp.Span, kind int, key Key, state keyState,
	start, end int64, waiting int) (stored, duplicate bool, err error) {
	c := &in.calls
	if c.insert == nil {
		if err := in.tx.QueryRowContext(ctx, "SELECT count(*) FROM call_span").Scan(&c.stored); err != nil {
			return false, false, fmt.Errorf("호출 span 세기: %w", err)
		}
		c.insert, err = in.tx.PrepareContext(ctx, `INSERT INTO call_span
			(trace_id, span_id, parent_id, kind, service, method, route, key_limit, window_start, duration_ns, waiting, received_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`)
		if err != nil {
			return false, false, fmt.Errorf("호출 span 저장 준비: %w", err)
		}
	}
	if c.stored >= in.s.cfg.MaxCallSpans {
		in.report.Calls.SpanLimit++
		return false, false, nil
	}
	limited := 0
	if state == keyLimited {
		limited = 1
	}
	res, err := c.insert.ExecContext(ctx, sp.TraceID, sp.SpanID, string(sp.ParentSpanID), kind, service, key.Method, key.Route,
		limited, windowOf(end), end-start, waiting, in.now.Unix())
	if err != nil {
		return false, false, fmt.Errorf("호출 span 저장: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, false, fmt.Errorf("호출 span 저장: %w", err)
	}
	if n == 0 {
		in.report.Calls.DuplicateSpans++
		return false, true, nil
	}
	c.stored++
	return true, false, nil
}

// saveCallStats는 창마다의 수를 더한다. Pending은 저장하지 않고 읽을 때 뺀다.
func saveCallStats(ctx context.Context, tx *sql.Tx, stats map[int64]*CallStats) error {
	for start, st := range stats {
		if _, err := tx.ExecContext(ctx, `INSERT INTO call_stats
			(window_start, received, matched, no_parent, unmatched_client, unmatched_caller, parent_not_client,
			caller_not_server, rejected_callee, rejected_caller, rejected_chain, dropped_limit)
			VALUES (?, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0) ON CONFLICT DO NOTHING`, start); err != nil {
			return fmt.Errorf("sketch: 호출 통계 저장: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE call_stats SET
			received = received + ?, matched = matched + ?, no_parent = no_parent + ?,
			unmatched_client = unmatched_client + ?, unmatched_caller = unmatched_caller + ?,
			parent_not_client = parent_not_client + ?, caller_not_server = caller_not_server + ?,
			rejected_callee = rejected_callee + ?, rejected_caller = rejected_caller + ?,
			rejected_chain = rejected_chain + ?, dropped_limit = dropped_limit + ? WHERE window_start = ?`,
			st.Received, st.Matched, st.NoParent, st.UnmatchedClient, st.UnmatchedCaller, st.ParentNotClient,
			st.CallerNotServer, st.RejectedCallee, st.RejectedCaller, st.RejectedChain, st.DroppedLimit, start); err != nil {
			return fmt.Errorf("sketch: 호출 통계 저장: %w", err)
		}
	}
	return nil
}

// callSpan은 call_span의 한 행이다.
type callSpan struct {
	id, parent string
	kind       int
	key        Key
	limited    bool
	window     int64
	duration   int64
	waiting    int
}

type verdict int

const (
	matched verdict = iota
	missingClient
	missingCaller
	parentNotClient
	callerNotServer
	rejectedCaller
	rejectedChain
	droppedLimit
)

// findCaller는 불리는 쪽 SERVER span에서 부르는 쪽까지 거슬러 올라간다.
func findCaller(spans map[string]*callSpan, callee *callSpan) (verdict, *callSpan, *callSpan) {
	client := spans[callee.parent]
	switch {
	case client == nil:
		return missingClient, nil, nil
	case client == callee:
		return rejectedChain, nil, nil
	case client.kind != kindClient:
		return parentNotClient, nil, nil
	}
	n := client
	for range maxCallChain {
		if n.parent == "" {
			return callerNotServer, nil, nil
		}
		n = spans[n.parent]
		switch {
		case n == nil:
			return missingCaller, nil, nil
		case n == callee:
			return rejectedChain, nil, nil
		// 서비스가 바뀌면 그 위의 엔드포인트가 직접 부른 것이 아니다.
		case n.key.Service != client.key.Service:
			return callerNotServer, nil, nil
		case n.kind != kindServer:
			continue
		case n.limited:
			return droppedLimit, nil, nil
		case n.key.Route == "":
			return rejectedCaller, nil, nil
		}
		return matched, client, n
	}
	return rejectedChain, nil, nil
}

// matcher는 트랜잭션 하나에서 맞춘 호출을 모은다.
type matcher struct {
	s       *Store
	tx      *sql.Tx
	stats   map[int64]*CallStats
	windows map[int64]*callWindow
}

// callWindow는 이번에 건드리는 시간 창 하나의 짝이다.
type callWindow struct {
	keys       map[CallKey]bool // DB에 있는 짝과 이번에 넣을 짝
	perService map[string]int   // keys의 부르는 서비스별 수
	pending    map[CallKey]*delta
}

func (w *callWindow) add(k CallKey) {
	w.keys[k] = true
	w.perService[k.Caller.Service]++
}

// MatchCalls는 남긴 span에서 호출의 짝을 찾아 누적하고, CallWait가 지난 span을 지운다.
// 짝이 여러 파일에 나뉘므로 파일을 모두 넣은 뒤에 부른다.
func (s *Store) MatchCalls(ctx context.Context, now time.Time) (MatchReport, error) {
	var r MatchReport
	for after, more := "", true; more; {
		var n int64
		var err error
		if after, n, more, err = s.matchTraces(ctx, after); err != nil {
			return MatchReport{}, err
		}
		r.Matched += n
	}
	var err error
	if r.Unmatched, err = s.expireCallSpans(ctx, now); err != nil {
		return MatchReport{}, err
	}
	return r, nil
}

// matchTraces는 after 다음의 trace를 matchBatch개까지 맞춘다.
func (s *Store) matchTraces(ctx context.Context, after string) (last string, found int64, more bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, false, fmt.Errorf("sketch: 트랜잭션 시작: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	traces, err := waitingTraces(ctx, tx, after)
	if err != nil || len(traces) == 0 {
		return "", 0, false, err
	}
	m := &matcher{s: s, tx: tx, stats: map[int64]*CallStats{}, windows: map[int64]*callWindow{}}
	for _, id := range traces {
		if err := m.trace(ctx, id); err != nil {
			return "", 0, false, err
		}
	}
	if err := m.save(ctx); err != nil {
		return "", 0, false, err
	}
	for _, st := range m.stats {
		found += st.Matched
	}
	if err := tx.Commit(); err != nil {
		return "", 0, false, fmt.Errorf("sketch: 호출 커밋: %w", err)
	}
	return traces[len(traces)-1], found, len(traces) == matchBatch, nil
}

func waitingTraces(ctx context.Context, tx *sql.Tx, after string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT trace_id FROM call_span
		WHERE waiting > 0 AND trace_id > ? ORDER BY trace_id LIMIT ?`, after, matchBatch)
	if err != nil {
		return nil, fmt.Errorf("sketch: 기다리는 호출 읽기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sketch: 기다리는 호출 읽기: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sketch: 기다리는 호출 읽기: %w", err)
	}
	return out, nil
}

func (m *matcher) trace(ctx context.Context, id string) error {
	spans, err := m.read(ctx, id)
	if err != nil {
		return err
	}
	if len(spans) > m.s.cfg.MaxTraceSpans {
		return m.dropTrace(ctx, id)
	}
	for _, sp := range spans {
		if sp.waiting == waitNone {
			continue
		}
		waiting := waitNone
		v, client, caller := findCaller(spans, sp)
		st := callStats(m.stats, sp.window)
		switch v {
		case missingClient:
			waiting = waitClient
		case missingCaller:
			waiting = waitCaller
		case parentNotClient:
			st.ParentNotClient++
		case callerNotServer:
			st.CallerNotServer++
		case rejectedCaller:
			st.RejectedCaller++
		case rejectedChain:
			st.RejectedChain++
		case droppedLimit:
			st.DroppedLimit++
		case matched:
			if err := m.add(ctx, sp.window, CallKey{Caller: caller.key, Callee: sp.key}, client.duration, st); err != nil {
				return err
			}
		}
		if waiting == sp.waiting {
			continue
		}
		if _, err := m.tx.ExecContext(ctx, "UPDATE call_span SET waiting = ? WHERE trace_id = ? AND span_id = ?", waiting, id, sp.id); err != nil {
			return fmt.Errorf("sketch: 호출 판정 저장: %w", err)
		}
	}
	return nil
}

// read는 trace의 span을 상한보다 하나 많은 데까지만 읽는다.
func (m *matcher) read(ctx context.Context, id string) (map[string]*callSpan, error) {
	rows, err := m.tx.QueryContext(ctx, `SELECT span_id, parent_id, kind, service, method, route, key_limit, window_start, duration_ns, waiting
		FROM call_span WHERE trace_id = ? LIMIT ?`, id, m.s.cfg.MaxTraceSpans+1)
	if err != nil {
		return nil, fmt.Errorf("sketch: 호출 span 읽기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]*callSpan{}
	for rows.Next() {
		sp := &callSpan{}
		if err := rows.Scan(&sp.id, &sp.parent, &sp.kind, &sp.key.Service, &sp.key.Method, &sp.key.Route,
			&sp.limited, &sp.window, &sp.duration, &sp.waiting); err != nil {
			return nil, fmt.Errorf("sketch: 호출 span 읽기: %w", err)
		}
		out[sp.id] = sp
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sketch: 호출 span 읽기: %w", err)
	}
	return out, nil
}

// dropTrace는 상한을 넘은 trace에서 기다리던 호출을 모두 버린 것으로 센다.
func (m *matcher) dropTrace(ctx context.Context, id string) error {
	counts, err := waitingCounts(ctx, m.tx, "trace_id = ?", id)
	if err != nil {
		return err
	}
	for _, c := range counts {
		callStats(m.stats, c.window).DroppedLimit += c.n
	}
	if _, err := m.tx.ExecContext(ctx, "UPDATE call_span SET waiting = 0 WHERE trace_id = ? AND waiting > 0", id); err != nil {
		return fmt.Errorf("sketch: 호출 판정 저장: %w", err)
	}
	return nil
}

type waitingCount struct {
	window  int64
	waiting int
	n       int64
}

func waitingCounts(ctx context.Context, tx *sql.Tx, where string, arg any) ([]waitingCount, error) {
	rows, err := tx.QueryContext(ctx, `SELECT window_start, waiting, count(*) FROM call_span
		WHERE waiting > 0 AND `+where+" GROUP BY window_start, waiting", arg)
	if err != nil {
		return nil, fmt.Errorf("sketch: 기다리는 호출 세기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []waitingCount
	for rows.Next() {
		var c waitingCount
		if err := rows.Scan(&c.window, &c.waiting, &c.n); err != nil {
			return nil, fmt.Errorf("sketch: 기다리는 호출 세기: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sketch: 기다리는 호출 세기: %w", err)
	}
	return out, nil
}

// add는 맞춘 호출 하나를 창에 더한다. 짝의 수가 상한이면 버린 수로 센다.
func (m *matcher) add(ctx context.Context, start int64, k CallKey, duration int64, st *CallStats) error {
	w := m.windows[start]
	if w == nil {
		var err error
		if w, err = m.window(ctx, start); err != nil {
			return err
		}
		m.windows[start] = w
	}
	if !w.keys[k] {
		if len(w.keys) >= m.s.cfg.MaxCallsPerWindow || w.perService[k.Caller.Service] >= m.s.cfg.MaxCallsPerService {
			st.DroppedLimit++
			return nil
		}
		w.add(k)
	}
	d := w.pending[k]
	if d == nil {
		d = &delta{sketch: m.s.newSketch()}
		w.pending[k] = d
	}
	if err := d.sketch.Add(float64(duration) / 1e6); err != nil {
		return fmt.Errorf("sketch: 호출 스케치 누적: %w", err)
	}
	d.requests++
	st.Matched++
	return nil
}

const callKeyColumns = "caller_service, caller_method, caller_route, callee_service, callee_method, callee_route"

func (k *CallKey) columns() []any {
	return []any{&k.Caller.Service, &k.Caller.Method, &k.Caller.Route, &k.Callee.Service, &k.Callee.Method, &k.Callee.Route}
}

func (m *matcher) window(ctx context.Context, start int64) (*callWindow, error) {
	w := &callWindow{keys: map[CallKey]bool{}, perService: map[string]int{}, pending: map[CallKey]*delta{}}
	rows, err := m.tx.QueryContext(ctx, "SELECT "+callKeyColumns+" FROM call_window WHERE window_start = ?", start)
	if err != nil {
		return nil, fmt.Errorf("sketch: 기존 호출 읽기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k CallKey
		if err := rows.Scan(k.columns()...); err != nil {
			return nil, fmt.Errorf("sketch: 기존 호출 읽기: %w", err)
		}
		w.add(k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sketch: 기존 호출 읽기: %w", err)
	}
	return w, nil
}

func (m *matcher) save(ctx context.Context) error {
	for start, w := range m.windows {
		for k, d := range w.pending {
			if err := m.saveCall(ctx, start, k, d); err != nil {
				return err
			}
		}
	}
	return saveCallStats(ctx, m.tx, m.stats)
}

func (m *matcher) saveCall(ctx context.Context, start int64, k CallKey, d *delta) error {
	args := append([]any{start}, k.columns()...)
	var calls, revision int64
	var blob []byte
	err := m.tx.QueryRowContext(ctx, "SELECT call_count, revision, sketch FROM call_window WHERE window_start = ? AND ("+
		callKeyColumns+") = (?, ?, ?, ?, ?, ?)", args...).Scan(&calls, &revision, &blob)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("sketch: 기존 호출 읽기: %w", err)
	default:
		old, err := m.s.decodeSketch(blob, calls, start)
		if err != nil {
			return err
		}
		if err := d.sketch.MergeWith(old); err != nil {
			return fmt.Errorf("sketch: 호출 스케치 병합: %w", err)
		}
	}
	var encoded []byte
	d.sketch.Encode(&encoded, false)
	if _, err := m.tx.ExecContext(ctx, "INSERT OR REPLACE INTO call_window (window_start, "+callKeyColumns+
		", call_count, revision, sketch) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		append(args, calls+d.requests, revision+1, encoded)...); err != nil {
		return fmt.Errorf("sketch: 호출 저장: %w", err)
	}
	return nil
}

// expireCallSpans는 들어온 지 CallWait가 지난 span을 지우고, 그때까지 기다리던 호출을 짝을 못 찾은 것으로 센다.
func (s *Store) expireCallSpans(ctx context.Context, now time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sketch: 트랜잭션 시작: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cutoff := now.Add(-s.cfg.CallWait).Unix()
	counts, err := waitingCounts(ctx, tx, "received_at <= ?", cutoff)
	if err != nil {
		return 0, err
	}
	stats := map[int64]*CallStats{}
	var unmatched int64
	for _, c := range counts {
		unmatched += c.n
		if c.waiting == waitClient {
			callStats(stats, c.window).UnmatchedClient += c.n
		} else {
			callStats(stats, c.window).UnmatchedCaller += c.n
		}
	}
	if err := saveCallStats(ctx, tx, stats); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM call_span WHERE received_at <= ?", cutoff); err != nil {
		return 0, fmt.Errorf("sketch: 호출 span 지우기: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sketch: 호출 커밋: %w", err)
	}
	return unmatched, nil
}

// CallSnapshot은 판정과 짝별 집계를 같은 읽기 트랜잭션에서 읽는다.
func (s *Store) CallSnapshot(ctx context.Context, from, to time.Time) (CallSnapshot, error) {
	if err := checkRange(from, to); err != nil {
		return CallSnapshot{}, err
	}
	tx, err := s.readTx(ctx)
	if err != nil {
		return CallSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()

	snap := CallSnapshot{RelativeAccuracy: s.cfg.RelativeAccuracy}
	if snap.Stats, err = readCallStats(ctx, tx, from, to); err != nil {
		return CallSnapshot{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+callKeyColumns+`, window_start, call_count, revision, sketch FROM call_window
		WHERE window_start >= ? AND window_start < ? ORDER BY window_start, `+callKeyColumns, from.Unix(), to.Unix())
	if err != nil {
		return CallSnapshot{}, fmt.Errorf("sketch: 호출 읽기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var w CallWindow
		var start int64
		var blob []byte
		if err := rows.Scan(append(w.columns(), &start, &w.Calls, &w.Revision, &blob)...); err != nil {
			return CallSnapshot{}, fmt.Errorf("sketch: 호출 읽기: %w", err)
		}
		var d *ddsketch.DDSketch
		if d, err = s.decodeSketch(blob, w.Calls, start); err != nil {
			return CallSnapshot{}, err
		}
		if w.P50, err = d.GetValueAtQuantile(0.5); err != nil {
			return CallSnapshot{}, fmt.Errorf("sketch: 분위수 계산: %w", err)
		}
		w.Start = time.Unix(start, 0).UTC()
		snap.Calls = append(snap.Calls, w)
	}
	if err := rows.Err(); err != nil {
		return CallSnapshot{}, fmt.Errorf("sketch: 호출 읽기: %w", err)
	}
	return snap, nil
}

func readCallStats(ctx context.Context, tx *sql.Tx, from, to time.Time) ([]CallStats, error) {
	var out []CallStats
	for t := from.UTC(); t.Before(to); t = t.Add(time.Hour) {
		out = append(out, CallStats{Start: t})
	}
	rows, err := tx.QueryContext(ctx, `SELECT window_start, received, matched, no_parent, unmatched_client, unmatched_caller,
		parent_not_client, caller_not_server, rejected_callee, rejected_caller, rejected_chain, dropped_limit
		FROM call_stats WHERE window_start >= ? AND window_start < ?`, from.Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("sketch: 호출 통계 읽기: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var start int64
		var st CallStats
		if err := rows.Scan(&start, &st.Received, &st.Matched, &st.NoParent, &st.UnmatchedClient, &st.UnmatchedCaller,
			&st.ParentNotClient, &st.CallerNotServer, &st.RejectedCallee, &st.RejectedCaller, &st.RejectedChain, &st.DroppedLimit); err != nil {
			return nil, fmt.Errorf("sketch: 호출 통계 읽기: %w", err)
		}
		st.Start = time.Unix(start, 0).UTC()
		st.Pending = st.Received - st.decided()
		out[(start-from.Unix())/3600] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sketch: 호출 통계 읽기: %w", err)
	}
	return out, nil
}
