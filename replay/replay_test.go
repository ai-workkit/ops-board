package replay

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/metrics"
)

var zero = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

func minute(m int) time.Time { return zero.Add(time.Duration(m) * time.Minute) }

// between은 [from, to]분에 값이 있는 시계열이다.
type between struct {
	labels   map[string]string
	from, to int
}

// fakeEngine은 식마다 정해 둔 시각에 값을 낸다. 점 상한을 넘는 조회는 Prometheus처럼 거부한다.
type fakeEngine struct {
	parsed map[string]metrics.Parsed
	data   map[string][]between
	calls  int
}

func (f *fakeEngine) Parse(_ context.Context, expr string) (metrics.Parsed, error) {
	return f.parsed[expr], nil
}

func (f *fakeEngine) Range(_ context.Context, expr string, from, to time.Time, step time.Duration) ([]metrics.Series, error) {
	f.calls++
	if to.Sub(from)/step+1 > maxPoints {
		return nil, errors.New("점이 너무 많음")
	}
	expr = strings.TrimSuffix(strings.TrimPrefix(expr, "group without () (\n"), "\n)")
	var out []metrics.Series
	for _, b := range f.data[expr] {
		s := metrics.Series{Labels: b.labels}
		for at := from; !at.After(to); at = at.Add(step) {
			if !at.Before(minute(b.from)) && !at.After(minute(b.to)) {
				s.Points = append(s.Points, metrics.Point{At: at, Value: 1})
			}
		}
		if len(s.Points) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

var order = map[string]string{"service": "order"}

// engine의 식 low와 high는 지표 m, ratio는 m과 e를 읽는다. 장애는 100~130분이고 40분에 잡음이 있다.
func engine() *fakeEngine {
	return &fakeEngine{
		parsed: map[string]metrics.Parsed{
			"low":   {Selectors: []string{"m"}, Lookback: 5 * time.Minute},
			"high":  {Selectors: []string{"m"}, Lookback: 5 * time.Minute},
			"ratio": {Selectors: []string{"m", "e"}, Lookback: 5 * time.Minute},
		},
		data: map[string][]between{
			"low":      {{order, 40, 41}, {order, 100, 130}},
			"count(m)": {{nil, -60, 300}},
			"count(e)": {{nil, 100, 130}},
		},
	}
}

func file(name string, rules ...Rule) RuleFile {
	return RuleFile{Alerts: map[string][]Rule{name: rules}}
}

func rule(expr string, hold int) Rule {
	return Rule{Expr: expr, For: time.Duration(hold) * time.Minute, Interval: time.Minute}
}

func incident() Incident {
	return Incident{ID: "i", Start: minute(100), End: minute(130), Alerts: []string{"A"}, Labels: order}
}

func compare(t *testing.T, e Engine, before, after RuleFile, i Incident) (IncidentResult, AlertResult) {
	t.Helper()
	res, err := Compare(t.Context(), e, before, after, []Incident{i}, zero, minute(200))
	if err != nil {
		t.Fatal(err)
	}
	return res.Incidents[0], res.Alerts[0]
}

func TestVerdicts(t *testing.T) {
	low, late, never := file("A", rule("low", 0)), file("A", rule("low", 7)), file("A", rule("high", 0))
	for name, c := range map[string]struct {
		before, after RuleFile
		verdict       Verdict
		delay         any
	}{
		"missed":      {low, never, Missed, nil},
		"removed":     {low, RuleFile{}, Missed, nil},
		"late":        {low, late, Late, int64(420)},
		"same":        {low, low, Same, int64(0)},
		"earlier":     {late, low, Earlier, int64(-420)},
		"caught":      {never, low, Caught, nil},
		"missed_both": {never, never, MissedBoth, nil},
		// 이름이 같은 규칙이 여럿이면 먼저 울린 것을 본다.
		"same_name": {low, file("A", rule("high", 0), rule("low", 3), rule("low", 7)), Late, int64(180)},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := compare(t, engine(), c.before, c.after, incident())
			var delay any
			if got.DelaySeconds != nil {
				delay = *got.DelaySeconds
			}
			if got.Verdict != c.verdict || got.Reason != "" || delay != c.delay {
				t.Errorf("%+v delay %v", got, delay)
			}
		})
	}
}

// 확인하지 못한 장애는 놓친 장애로도, 놓치지 않은 장애로도 세지 않는다.
func TestUndecided(t *testing.T) {
	low, never := file("A", rule("low", 0)), file("A", rule("high", 0))
	for name, c := range map[string]struct {
		after  RuleFile
		change func(*Incident, *fakeEngine)
		reason string
	}{
		"no_start":       {never, func(i *Incident, _ *fakeEngine) { i.Start = time.Time{} }, ReasonNoTime},
		"no_end":         {never, func(i *Incident, _ *fakeEngine) { i.End = time.Time{} }, ReasonNoTime},
		"before_range":   {never, func(i *Incident, _ *fakeEngine) { i.Start = minute(-1) }, ReasonOutOfRange},
		"after_range":    {never, func(i *Incident, _ *fakeEngine) { i.End = minute(201) }, ReasonOutOfRange},
		"between_steps":  {never, func(i *Incident, _ *fakeEngine) { i.Start, i.End = minute(60).Add(1e9), minute(60).Add(9e9) }, ReasonTooShort},
		"retention":      {never, func(_ *Incident, e *fakeEngine) { e.data["count(m)"][0].from = 131 }, ReasonNoData},
		"retention_lead": {low, func(_ *Incident, e *fakeEngine) { e.data["count(m)"][0].from = 96 }, ReasonNoData},
		"retention_for": {file("A", rule("low", 50)), func(_ *Incident, e *fakeEngine) { e.data["count(m)"][0].from = 60 },
			ReasonNoData},
		"gap_in_incident": {never, func(_ *Incident, e *fakeEngine) { e.data["count(m)"] = []between{{nil, -60, 110}, {nil, 112, 300}} }, ReasonPartial},
		"never_collected": {file("A", rule("ratio", 0)), func(*Incident, *fakeEngine) {}, ReasonPartial},
		"old_only": {never, func(_ *Incident, e *fakeEngine) {
			e.parsed["low"], e.data["low"] = metrics.Parsed{Selectors: []string{"m", "e"}}, nil
		}, ReasonPartial},
		"no_selector": {file("A", rule("vector", 0)), func(_ *Incident, e *fakeEngine) { e.parsed["vector"] = metrics.Parsed{} },
			ReasonNoData},
	} {
		t.Run(name, func(t *testing.T) {
			i, e := incident(), engine()
			c.change(&i, e)
			got, _ := compare(t, e, low, c.after, i)
			if got.Verdict != Undecided || got.Reason != c.reason || got.DelaySeconds != nil {
				t.Errorf("%+v", got)
			}
		})
	}
}

// 오류 지표처럼 평소에 없는 지표가 있어도 울린 장애는 판정한다.
func TestFiredWithPartialData(t *testing.T) {
	e := engine()
	e.data["ratio"] = []between{{order, 102, 130}}
	got, a := compare(t, e, file("A", rule("low", 0)), file("A", rule("ratio", 0)), incident())
	if got.Verdict != Late || *got.DelaySeconds != 120 || *a.Fewer != 1 {
		t.Errorf("%+v %+v", got, a)
	}
}

func TestIncidentLabels(t *testing.T) {
	e := engine()
	e.data["low"] = []between{{map[string]string{"service": "search"}, 100, 130}}
	got, a := compare(t, e, file("A", rule("low", 0)), file("A", rule("low", 0)), incident())
	if got.Verdict != MissedBoth || *a.Old.Total != 1 || *a.Old.OutsideIncident != 1 {
		t.Errorf("%+v %+v", got, a)
	}
}

// 규칙이 붙이는 라벨도 울린 경보의 라벨이고, 시계열의 라벨을 덮는다.
func TestRuleLabels(t *testing.T) {
	e := engine()
	e.data["low"][1].labels = map[string]string{"service": "search"}
	labeled := rule("low", 0)
	labeled.Labels = order
	got, _ := compare(t, e, file("A", rule("low", 0)), file("A", labeled), incident())
	if got.Verdict != Caught {
		t.Errorf("%+v", got)
	}
}

// 시작 전부터 울리던 경보는 시작할 때 안 것으로 센다. 앞서 울린 만큼을 늦어진 시간에 더하지 않는다.
func TestAlreadyFiring(t *testing.T) {
	e := engine()
	e.data["low"] = []between{{order, 80, 130}}
	got, a := compare(t, e, file("A", rule("low", 0)), file("A", rule("low", 25)), incident())
	if !got.Old.Equal(minute(100)) || !got.New.Equal(minute(105)) || *got.DelaySeconds != 300 || *a.Old.OutsideIncident != 0 {
		t.Errorf("%+v %+v", got, a)
	}
}

func TestRings(t *testing.T) {
	low, quiet := file("A", rule("low", 0)), file("A", rule("low", 2))
	number := func(n *int) int {
		if n == nil {
			return -1
		}
		return *n
	}
	for name, c := range map[string]struct {
		before, after RuleFile
		change        func(*Incident, *fakeEngine)
		want          [6]int // 옛 전체·장애 밖, 새 전체·장애 밖, 줄어든 전체·장애 밖. -1은 null
		reason        string // 새 규칙의 이유
	}{
		"quiet":   {low, quiet, func(*Incident, *fakeEngine) {}, [6]int{2, 1, 1, 0, 1, 1}, ""},
		"noisier": {quiet, low, func(*Incident, *fakeEngine) {}, [6]int{1, 0, 2, 1, -1, -1}, ""},
		"no_time": {low, quiet, func(i *Incident, _ *fakeEngine) { i.End = time.Time{} }, [6]int{2, -1, 1, -1, 1, -1}, ReasonNoTime},
		"retention": {low, quiet, func(_ *Incident, e *fakeEngine) { e.data["count(m)"][0].from = 10 },
			[6]int{-1, -1, -1, -1, -1, -1}, ReasonNoData},
		"cut_at_end": {low, quiet, func(_ *Incident, e *fakeEngine) { e.data["count(m)"][0].to = 199 },
			[6]int{-1, -1, -1, -1, -1, -1}, ReasonNoData},
		"never_collected": {low, file("A", rule("ratio", 0)), func(_ *Incident, e *fakeEngine) { delete(e.data, "count(e)") },
			[6]int{2, 1, -1, -1, -1, -1}, ReasonPartial},
		"removed": {low, RuleFile{}, func(*Incident, *fakeEngine) {}, [6]int{2, 1, 0, 0, 2, 1}, ""},
		// 기간이 시작될 때 이미 울리던 것은 세고, 그 전에 끝난 것은 세지 않는다.
		"edge": {low, quiet, func(_ *Incident, e *fakeEngine) {
			e.data["low"] = []between{{order, -6, -4}, {order, -2, 0}, {order, 200, 210}}
		}, [6]int{2, 2, 1, 1, 1, 1}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			i, e := incident(), engine()
			c.change(&i, e)
			_, a := compare(t, e, c.before, c.after, i)
			got := [6]int{number(a.Old.Total), number(a.Old.OutsideIncident), number(a.New.Total), number(a.New.OutsideIncident),
				number(a.Fewer), number(a.FewerOutside)}
			if got != c.want || a.New.Reason != c.reason {
				t.Errorf("%v %q", got, a.New.Reason)
			}
		})
	}
}

// 한 달을 1분 간격으로 돌리면 점 상한을 넘는다. 나눠 읽어도 이어진 울림은 하나다.
func TestLongRange(t *testing.T) {
	e := engine()
	e.data["low"] = []between{{order, 10900, 11100}}
	e.data["count(m)"] = []between{{nil, -200, 50000}}
	res, err := Compare(t.Context(), e, file("A", rule("low", 0)), file("A", rule("low", 150)), nil, zero, minute(43200))
	if err != nil {
		t.Fatal(err)
	}
	if a := res.Alerts[0]; *a.Old.Total != 1 || *a.New.Total != 1 || e.calls != 16 {
		t.Errorf("%+v 조회 %d번", a, e.calls)
	}
}

const rulesYAML = `groups:
  - name: shop
    interval: 30s
    labels: {severity: ticket, team: a}
    rules:
      - {record: "job:e", expr: "sum(e)"}
      - {alert: A, expr: "x > 1", for: 1h30m, labels: {severity: page}, annotations: {summary: s}}
  - name: other
    rules:
      - {alert: A, expr: "x > 2"}
`

func TestLoadRules(t *testing.T) {
	f, err := LoadRules(strings.NewReader(rulesYAML), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{{"x > 1", 90 * time.Minute, 30 * time.Second, map[string]string{"severity": "page", "team": "a"}},
		{"x > 2", 0, time.Minute, map[string]string{}}}
	if len(f.Alerts) != 1 || !reflect.DeepEqual(f.Alerts["A"], want) || len(f.Version) != 16 {
		t.Errorf("%+v", f)
	}
	for name, r := range map[string][2]string{
		"keep_firing_for": {"for: 1h30m", "keep_firing_for: 5m"},
		"query_offset":    {"interval: 30s", "query_offset: 1m"},
		"bad_for":         {"1h30m", "90 minutes"},
		"millisecond":     {"1h30m", "1500ms"},
		"overflow":        {"1h30m", "2000000000y"},
		"zero_interval":   {"interval: 30s", "interval: 0s"},
		"no_name":         {"alert: A, expr: \"x > 1\"", "expr: \"x > 1\""},
		"no_expr":         {"alert: A, expr: \"x > 1\"", "alert: A"},
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Replace(rulesYAML, r[0], r[1], 1)
			if _, err := LoadRules(strings.NewReader(text), time.Minute); text == rulesYAML || !errors.Is(err, ErrBadFile) {
				t.Errorf("%v", err)
			}
		})
	}
}

func TestLoadIncidents(t *testing.T) {
	const text = `schema: ops-board.incidents.v1
incidents:
  - {id: a, start: 2026-12-20T03:00:00+09:00, end: "2026-12-20T03:30:00+09:00", alerts: [A], labels: {service: order}}
  - {id: b, start: "2026-12-21T00:00:00Z", alerts: [A]}
`
	got, err := LoadIncidents(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].Start.Equal(zero.Add(-6*time.Hour)) || !got[0].timed() || got[0].Labels["service"] != "order" || got[1].timed() {
		t.Errorf("%+v", got)
	}
	for name, r := range map[string][2]string{
		"schema":    {"incidents.v1", "incidents.v2"},
		"same_id":   {"id: b", "id: a"},
		"no_alerts": {`Z", alerts: [A]`, `Z"`},
		"bad_time":  {"2026-12-21T00:00:00Z", "어제"},
		"reversed":  {"03:30:00", "02:30:00"},
		"field":     {"start: \"", "began: \""},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.Replace(text, r[0], r[1], 1)
			if _, err := LoadIncidents(strings.NewReader(changed)); changed == text || !errors.Is(err, ErrBadFile) {
				t.Errorf("%v", err)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	f, err := LoadRules(strings.NewReader(rulesYAML), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	other, err := LoadRules(strings.NewReader(strings.Replace(rulesYAML, "sum(e)", "sum(f)", 1)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(f, f, []Incident{incident()}); err != nil {
		t.Error(err)
	}
	if err := Check(f, other, nil); !errors.Is(err, ErrBadFile) {
		t.Errorf("바뀐 기록 규칙: %v", err)
	}
	unknown := incident()
	unknown.Alerts = []string{"A", "Typo"}
	if err := Check(f, f, []Incident{unknown}); !errors.Is(err, ErrBadFile) {
		t.Errorf("모르는 경보: %v", err)
	}
	template := rule("x", 0)
	template.Labels = map[string]string{"service": "{{ $labels.app }}"}
	if err := Check(file("A", template), file("A", rule("x", 0)), []Incident{incident()}); !errors.Is(err, ErrBadFile) {
		t.Errorf("템플릿 라벨: %v", err)
	}
}
