package sketch

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// node는 trace 안의 span 하나다. route가 비면 라우트와 메서드 속성을 넣지 않는다.
type node struct {
	id, parent, kind, service, route string
	trace                            string // 비면 "t1"
	dur                              time.Duration
	end                              time.Time // 비면 hour+1분
}

var kinds = map[string]int{"internal": 1, "server": 2, "client": 3, "consumer": 5}

// traceDoc은 span마다 한 줄이다. 줄마다 다른 문서라 순서를 바꿔 넣을 수 있다.
func traceDoc(nodes ...node) string {
	var lines []string
	for _, n := range nodes {
		if n.trace == "" {
			n.trace = "t1"
		}
		if n.end.IsZero() {
			n.end = hour.Add(time.Minute)
		}
		attrs := []any{}
		attr := func(k, v string) any {
			return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
		}
		if n.route != "" {
			attrs = append(attrs, attr("http.route", n.route), attr("http.request.method", "GET"))
		}
		b, err := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": []any{attr("service.name", n.service)}},
			"scopeSpans": []any{map[string]any{"spans": []any{map[string]any{
				"traceId": n.trace, "spanId": n.id, "parentSpanId": n.parent, "kind": kinds[n.kind],
				"startTimeUnixNano": fmt.Sprint(n.end.Add(-n.dur).UnixNano()), "endTimeUnixNano": fmt.Sprint(n.end.UnixNano()),
				"attributes": attrs,
			}}}},
		}}})
		if err != nil {
			panic(err)
		}
		lines = append(lines, string(b))
	}
	return strings.Join(lines, "\n")
}

// call은 a/가 b/를 부르는 온전한 호출이다. id는 trace 이름이다.
func call(id, a, b string) []node {
	return []node{
		{trace: id, id: "1", kind: "server", service: a, route: "/"},
		{trace: id, id: "2", parent: "1", kind: "client", service: a, dur: 100 * time.Millisecond},
		{trace: id, id: "3", parent: "2", kind: "server", service: b, route: "/"},
	}
}

func match(t *testing.T, s *Store, at time.Time) MatchReport {
	t.Helper()
	r, err := s.MatchCalls(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// calls는 hour 창의 짝과 판정이다. 판정의 합과 기다리는 행의 수를 늘 대조한다.
func calls(t *testing.T, s *Store) ([]string, CallStats) {
	t.Helper()
	snap, err := s.CallSnapshot(t.Context(), hour, hour.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	st := snap.Stats[0]
	var waiting, sum int64
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM call_span WHERE waiting > 0 AND window_start = ?", hour.Unix()).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range snap.Calls {
		out = append(out, fmt.Sprintf("%s%s>%s%s=%d", c.Caller.Service, c.Caller.Route, c.Callee.Service, c.Callee.Route, c.Calls))
		sum += c.Calls
	}
	if st.Pending != waiting || st.Matched != sum {
		t.Errorf("Pending %d, 기다리는 행 %d. Matched %d, 호출 수의 합 %d", st.Pending, waiting, st.Matched, sum)
	}
	st.Start = time.Time{}
	return out, st
}

func chain(steps int) []node {
	nodes := []node{{id: "s", kind: "server", service: "a", route: "/a"}}
	parent := "s"
	for i := range steps - 1 {
		id := fmt.Sprintf("i%d", i)
		nodes = append(nodes, node{id: id, parent: parent, kind: "internal", service: "a"})
		parent = id
	}
	return append(nodes, node{id: "c", parent: parent, kind: "client", service: "a"},
		node{id: "x", parent: "c", kind: "server", service: "b", route: "/b"})
}

func TestMatchCallsVerdicts(t *testing.T) {
	caller := node{id: "s", kind: "server", service: "a", route: "/a"}
	client := node{id: "c", parent: "s", kind: "client", service: "a"}
	callee := node{id: "x", parent: "c", kind: "server", service: "b", route: "/b"}
	with := func(n node, edit func(*node)) node { edit(&n); return n }
	long := strings.Repeat("f", 65)
	for name, c := range map[string]struct {
		nodes []node
		want  CallStats // Received와 Matched는 따로 적는다
		calls string
	}{
		"call": {[]node{caller, client, callee}, CallStats{Received: 2, Matched: 1, NoParent: 1}, "a/a>b/b=1"},
		"internal_between": {[]node{caller, {id: "i", parent: "s", kind: "internal", service: "a"}, with(client, func(n *node) { n.parent = "i" }), callee},
			CallStats{Received: 2, Matched: 1, NoParent: 1}, "a/a>b/b=1"},
		"nearest_server": {[]node{{id: "top", kind: "server", service: "a", route: "/top"}, with(caller, func(n *node) { n.parent = "top" }), client, callee},
			CallStats{Received: 3, Matched: 1, NoParent: 1, ParentNotClient: 1}, "a/a>b/b=1"},
		"self_call": {[]node{caller, client, with(callee, func(n *node) { n.service, n.route = "a", "/a" })},
			CallStats{Received: 2, Matched: 1, NoParent: 1}, "a/a>a/a=1"},
		"no_client": {[]node{caller, callee}, CallStats{Received: 2, NoParent: 1, Pending: 1}, ""},
		"no_caller": {[]node{client, callee}, CallStats{Received: 1, Pending: 1}, ""},
		"parent_is_server": {[]node{caller, with(callee, func(n *node) { n.parent = "s" })},
			CallStats{Received: 2, NoParent: 1, ParentNotClient: 1}, ""},
		"batch": {[]node{with(client, func(n *node) { n.parent = "" }), callee}, CallStats{Received: 1, CallerNotServer: 1}, ""},
		// b의 소비자가 부른 것을 메시지를 보낸 a/a의 호출로 적지 않는다.
		"other_service_above": {[]node{caller, {id: "m", parent: "s", kind: "consumer", service: "q"}, with(client, func(n *node) { n.parent, n.service = "m", "q" }), callee},
			CallStats{Received: 2, NoParent: 1, CallerNotServer: 1}, ""},
		"raw_callee": {[]node{caller, client, with(callee, func(n *node) { n.route = "/b/12345" })},
			CallStats{Received: 2, NoParent: 1, RejectedCallee: 1}, ""},
		"raw_caller": {[]node{with(caller, func(n *node) { n.route = "/a/12345" }), client, callee},
			CallStats{Received: 2, NoParent: 1, RejectedCaller: 1}, ""},
		"no_service": {[]node{with(caller, func(n *node) { n.service = "" }), with(client, func(n *node) { n.service = "" }), callee},
			CallStats{Received: 2, NoParent: 1, RejectedCaller: 1}, ""},
		"no_id":     {[]node{caller, client, with(callee, func(n *node) { n.id = "" })}, CallStats{Received: 2, NoParent: 1, RejectedCallee: 1}, ""},
		"long_id":   {[]node{caller, client, with(callee, func(n *node) { n.id = long })}, CallStats{Received: 2, NoParent: 1, RejectedCallee: 1}, ""},
		"no_id_top": {[]node{with(caller, func(n *node) { n.id = "" })}, CallStats{Received: 1, NoParent: 1}, ""},
		"longest":   {chain(maxCallChain), CallStats{Received: 2, Matched: 1, NoParent: 1}, "a/a>b/b=1"},
		"too_long":  {chain(maxCallChain + 1), CallStats{Received: 2, NoParent: 1, RejectedChain: 1}, ""},
		// 서로를 부모로 가리키면 불리는 쪽이 자기를 부른 것처럼 보인다.
		"mutual":      {[]node{with(callee, func(n *node) { n.service = "a" }), with(client, func(n *node) { n.parent = "x" })}, CallStats{Received: 1, RejectedChain: 1}, ""},
		"self_server": {[]node{with(callee, func(n *node) { n.parent = "x" })}, CallStats{Received: 1, RejectedChain: 1}, ""},
		"self_client": {[]node{with(client, func(n *node) { n.parent = "c" }), callee}, CallStats{Received: 1, RejectedChain: 1}, ""},
		"loop_above": {[]node{{id: "i", parent: "c", kind: "internal", service: "a"}, with(client, func(n *node) { n.parent = "i" }), callee},
			CallStats{Received: 1, RejectedChain: 1}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			// 부모가 먼저 오든 나중에 오든, 한 파일이든 여러 파일이든 같아야 한다.
			reversed := slices.Clone(c.nodes)
			slices.Reverse(reversed)
			for _, nodes := range [][]node{c.nodes, reversed} {
				s := open(t, DefaultConfig())
				for _, n := range nodes {
					ingestDoc(t, s, traceDoc(n))
				}
				match(t, s, now)
				got, st := calls(t, s)
				if strings.Join(got, " ") != c.calls || st != c.want {
					t.Errorf("%v %+v\nwant %s %+v", got, st, c.calls, c.want)
				}
			}
		})
	}
}

func TestMatchCallsP50IsClientDuration(t *testing.T) {
	s := open(t, DefaultConfig())
	for i, ms := range []time.Duration{100, 200, 900} {
		nodes := call(fmt.Sprint(i), "a", "b")
		nodes[0].dur, nodes[1].dur, nodes[2].dur = 5*time.Second, ms*time.Millisecond, time.Millisecond
		ingestDoc(t, s, traceDoc(nodes...))
	}
	match(t, s, now)
	snap, err := s.CallSnapshot(t.Context(), hour, hour.Add(time.Hour))
	if err != nil || len(snap.Calls) != 1 {
		t.Fatal(snap, err)
	}
	within(t, snap.Calls[0].P50, 200)
}

// 창은 불리는 쪽이 끝난 시각으로 정한다.
func TestMatchCallsWindowIsCalleeEnd(t *testing.T) {
	s := open(t, DefaultConfig())
	nodes := call("x", "a", "b")
	nodes[0].end, nodes[1].end = hour.Add(61*time.Minute), hour.Add(61*time.Minute)
	nodes[2].end = hour.Add(59 * time.Minute)
	ingestDoc(t, s, traceDoc(nodes...))
	match(t, s, now)
	if got, st := calls(t, s); len(got) != 1 || st.Received != 1 || st.Matched != 1 {
		t.Fatal(got, st)
	}
}

func TestMatchCallsWaits(t *testing.T) {
	s := open(t, DefaultConfig())
	nodes := call("x", "a", "b")
	ingestDoc(t, s, traceDoc(nodes[2]))
	missing := call("y", "a", "b")
	ingestDoc(t, s, traceDoc(missing[1], missing[2]))
	if r := match(t, s, now.Add(2*time.Hour-time.Second)); r != (MatchReport{}) {
		t.Fatalf("기다리는 중에 정함: %+v", r)
	}
	if _, st := calls(t, s); st.Pending != 2 {
		t.Fatalf("%+v", st)
	}
	if r := match(t, s, now.Add(2*time.Hour)); r.Unmatched != 2 {
		t.Fatalf("%+v", r)
	}
	// 지운 뒤에 온 부모는 이미 센 호출을 바꾸지 않는다.
	ingestAt(t, s, traceDoc(nodes[0], nodes[1]), now.Add(2*time.Hour))
	match(t, s, now.Add(2*time.Hour))
	got, st := calls(t, s)
	if len(got) != 0 || st != (CallStats{Received: 3, NoParent: 1, UnmatchedClient: 1, UnmatchedCaller: 1}) {
		t.Fatal(got, st)
	}
}

// 수집이 멈췄다가 밀린 파일을 한꺼번에 읽으면 span은 오래됐지만 짝은 함께 들어온다.
func TestMatchCallsBacklog(t *testing.T) {
	s := open(t, DefaultConfig())
	late := now.Add(48 * time.Hour)
	nodes := call("x", "a", "b")
	ingestAt(t, s, traceDoc(nodes[2]), late)
	ingestAt(t, s, traceDoc(nodes[0], nodes[1]), late)
	if r := match(t, s, late); r != (MatchReport{Matched: 1}) {
		t.Fatalf("%+v", r)
	}
}

func TestMatchCallsRevision(t *testing.T) {
	s := open(t, DefaultConfig())
	revision := func() int64 {
		snap, err := s.CallSnapshot(t.Context(), hour, hour.Add(time.Hour))
		if err != nil || len(snap.Calls) != 1 {
			t.Fatal(snap, err)
		}
		return snap.Calls[0].Revision
	}
	ingestDoc(t, s, traceDoc(call("x", "a", "b")...))
	match(t, s, now)
	match(t, s, now)
	if got := revision(); got != 1 {
		t.Fatalf("새 호출이 없는데 revision %d", got)
	}
	ingestDoc(t, s, traceDoc(call("y", "a", "b")...))
	match(t, s, now)
	if got := revision(); got != 2 {
		t.Fatalf("revision %d", got)
	}
}

func TestMatchCallsLimits(t *testing.T) {
	limit := func(window, service int) Config {
		cfg := DefaultConfig()
		cfg.MaxCallsPerWindow, cfg.MaxCallsPerService = window, service
		return cfg
	}
	for name, c := range map[string]struct {
		cfg  Config
		want string
	}{
		"window":  {limit(2, 2), "a/>x/=2 a/>y/=1"},
		"service": {limit(10, 2), "a/>x/=2 a/>y/=1 b/>x/=1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t, c.cfg)
			// 실행을 나눠도 저장된 짝을 합쳐 세고, 있던 짝은 계속 누적한다.
			for _, doc := range []string{
				traceDoc(append(call("1", "a", "x"), call("2", "a", "y")...)...),
				traceDoc(slices.Concat(call("3", "a", "z"), call("4", "a", "x"), call("5", "b", "x"))...),
			} {
				ingestDoc(t, s, doc)
				match(t, s, now)
			}
			got, st := calls(t, s)
			if strings.Join(got, " ") != c.want || st.DroppedLimit != 5-st.Matched {
				t.Fatal(got, st)
			}
		})
	}
}

// 엔드포인트의 키 수 상한에 걸린 끝은 어느 쪽이든 상한으로 센다.
func TestMatchCallsEndpointLimit(t *testing.T) {
	for name, first := range map[string]string{"callee": "b", "caller": "a"} {
		t.Run(name, func(t *testing.T) {
			s := open(t, limits(10, 1))
			ingestDoc(t, s, doc(get(first, "/first")))
			ingestDoc(t, s, traceDoc(call("x", "a", "b")...))
			match(t, s, now)
			if got, st := calls(t, s); len(got) != 0 || st.DroppedLimit != 1 {
				t.Fatal(got, st)
			}
		})
	}
}

func TestIngestCallSpanLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxCallSpans = 3
	s := open(t, cfg)
	ingestDoc(t, s, traceDoc(call("x", "a", "b")...))
	// 호출이 달라도 저장소에 있는 행을 합쳐 센다.
	r := ingestDoc(t, s, traceDoc(call("y", "a", "b")...))
	if r.Calls.SpanLimit != 3 || r.Accepted != 2 {
		t.Fatalf("%+v", r)
	}
	match(t, s, now)
	got, st := calls(t, s)
	if len(got) != 1 || st != (CallStats{Received: 4, Matched: 1, NoParent: 2, DroppedLimit: 1}) {
		t.Fatal(got, st)
	}
}

// 모든 요청이 한 trace가 된 입력은 상한을 넘으면 맞추지 않는다.
func TestMatchCallsTraceLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTraceSpans = 3
	s := open(t, cfg)
	big := append(call("big", "a", "b"), node{trace: "big", id: "4", parent: "2", kind: "server", service: "b", route: "/"})
	ingestDoc(t, s, traceDoc(slices.Concat(big, call("ok", "a", "b"))...))
	match(t, s, now)
	got, st := calls(t, s)
	if len(got) != 1 || st != (CallStats{Received: 5, Matched: 1, NoParent: 2, DroppedLimit: 2}) {
		t.Fatal(got, st)
	}
}

func TestMatchCallsDuplicateSpanID(t *testing.T) {
	s := open(t, DefaultConfig())
	nodes := call("x", "a", "b")
	ingestDoc(t, s, traceDoc(nodes...))
	match(t, s, now)
	// 다시 보낸 span과, 같은 ID를 쓰는 다른 span이 뒤에 온다.
	again, other := nodes[2], nodes[2]
	again.dur, other.service = time.Second, "c"
	for _, n := range []node{again, other, {trace: "x", id: "2", kind: "internal", service: "a"}} {
		if r := ingestDoc(t, s, traceDoc(n)); r.Calls.DuplicateSpans != 1 {
			t.Fatalf("%+v", r)
		}
	}
	match(t, s, now)
	got, st := calls(t, s)
	if strings.Join(got, " ") != "a/>b/=1" || st.Received != 2 {
		t.Fatal(got, st)
	}
}

func TestIngestCallBadTime(t *testing.T) {
	s := open(t, DefaultConfig())
	nodes := call("x", "a", "b")
	nodes[1].dur = -time.Second
	if r := ingestDoc(t, s, traceDoc(nodes...)); r.Calls != (CallReport{BadTime: 1}) {
		t.Fatalf("%+v", r.Calls)
	}
	match(t, s, now)
	if got, st := calls(t, s); len(got) != 0 || st.Pending != 1 {
		t.Fatal(got, st)
	}
}

// 트랜잭션 하나가 맞추는 수보다 trace가 많아도 모두 맞춘다.
func TestMatchCallsManyTraces(t *testing.T) {
	s := open(t, DefaultConfig())
	var nodes []node
	for i := range matchBatch + 1 {
		nodes = append(nodes, call(fmt.Sprint(i), "a", "b")...)
	}
	ingestDoc(t, s, traceDoc(nodes...))
	if r := match(t, s, now); r.Matched != matchBatch+1 {
		t.Fatalf("%+v", r)
	}
	if got, _ := calls(t, s); !reflect.DeepEqual(got, []string{fmt.Sprintf("a/>b/=%d", matchBatch+1)}) {
		t.Fatal(got)
	}
}

// 기다리던 호출의 창이 보관 기간을 넘겨 지워진 뒤에도 다음 실행이 실패하지 않는다.
func TestPruneDropsWaitingCalls(t *testing.T) {
	s := open(t, DefaultConfig())
	old := now.Add(-DefaultConfig().Retention).Add(time.Minute)
	n := call("x", "a", "b")[2]
	n.end = old
	ingestDoc(t, s, traceDoc(n))
	match(t, s, now)
	later := now.Add(3 * time.Hour)
	if _, err := s.Prune(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if r := match(t, s, later); r != (MatchReport{}) {
		t.Fatalf("%+v", r)
	}
	var rows int
	if err := s.db.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM call_span) + (SELECT count(*) FROM call_stats)").Scan(&rows); err != nil || rows != 0 {
		t.Fatal(rows, err)
	}
}

func TestPruneDropsOldCalls(t *testing.T) {
	s := open(t, DefaultConfig())
	ingestDoc(t, s, traceDoc(call("x", "a", "b")...))
	match(t, s, now)
	if _, err := s.Prune(t.Context(), now.Add(DefaultConfig().Retention)); err != nil {
		t.Fatal(err)
	}
	if got, st := calls(t, s); len(got) != 0 || st != (CallStats{}) {
		t.Fatal(got, st)
	}
}
