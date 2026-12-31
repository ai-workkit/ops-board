package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/replay"
)

const replayResponses = "testdata/replay.json"

// replayPrometheus는 실제 Prometheus에서 받아 둔 응답을 돌려준다. 자료와 받는 법은 local/replay-fixture.sh에 있다.
// REPLAY_PROMETHEUS가 있으면 그 서버에 묻고 응답을 파일에 더한다.
func replayPrometheus(t *testing.T) string {
	t.Helper()
	saved := map[string]json.RawMessage{}
	b, err := os.ReadFile(replayResponses)
	if err == nil {
		err = json.Unmarshal(b, &saved)
	}
	live := os.Getenv("REPLAY_PROMETHEUS")
	if err != nil && (live == "" || !errors.Is(err, fs.ErrNotExist)) {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path + "?" + r.URL.RawQuery
		if live != "" {
			resp, err := http.Get(live + key)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("%s: %d %s %v", key, resp.StatusCode, body, err)
				return
			}
			saved[key] = body
		}
		body, ok := saved[key]
		if !ok {
			t.Errorf("받아 두지 않은 조회: %s", key)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(func() {
		srv.Close()
		if live == "" {
			return
		}
		b, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(replayResponses, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	return srv.URL
}

const (
	replayRule = `groups:
  - name: shop
    rules:
      - alert: HighErrorRate
        expr: sum by (service) (rate(shop_errors_total[2m])) / sum by (service) (rate(shop_requests_total[2m])) > 0.05
        for: 1m
`
	replayIncidents = `schema: ops-board.incidents.v1
incidents:
  - {id: slow-order, start: "2026-12-20T03:00:00Z", end: "2026-12-20T03:30:00Z", alerts: [HighErrorRate], labels: {service: order}}
  - {id: down-order, start: "2026-12-20T04:30:00Z", end: "2026-12-20T05:00:00Z", alerts: [HighErrorRate], labels: {service: order}}
`
)

type replayRun struct{ url, old, new, incidents, spans string }

func newReplayRun(t *testing.T, url, after string) replayRun {
	t.Helper()
	return replayRun{url: url, old: file(t, "old.yaml", replayRule), new: file(t, "new.yaml", after),
		incidents: file(t, "incidents.yaml", replayIncidents), spans: filepath.Join(t.TempDir(), "spans.jsonl")}
}

func (r replayRun) args(more ...string) []string {
	return append([]string{"alert-replay", "--prometheus", r.url, "--old", r.old, "--new", r.new, "--incidents", r.incidents,
		"--from", "2026-12-20T00:30:00Z", "--to", "2026-12-20T06:00:00Z", "--spans-out", r.spans,
		"--bot-version", "test", "--trigger", "human", "--data-scope", "internal"}, more...)
}

func edited(t *testing.T, text, old, now string) string {
	t.Helper()
	out := strings.Replace(text, old, now, 1)
	if out == text {
		t.Fatalf("%q가 없음", old)
	}
	return out
}

func (r replayRun) run(t *testing.T, want int, more ...string) alertReplayOutput {
	t.Helper()
	got := runAt(t, now, r.args(more...)...)
	if got.code != want {
		t.Fatalf("%+v", got)
	}
	var out alertReplayOutput
	if err := json.Unmarshal([]byte(got.stdout), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func replayDelays(out alertReplayOutput) (verdicts [2]replay.Verdict, delays [2]int64) {
	for i, got := range out.Incidents {
		verdicts[i], delays[i] = got.Verdict, -1
		if got.DelaySeconds != nil {
			delays[i] = *got.DelaySeconds
		}
	}
	return verdicts, delays
}

// 식의 계산은 실제 Prometheus가 한 것이다. 옛 규칙은 잡음 3번(order 2번, search 1번)과 장애 2번에 울린다.
func TestReplayRuleChanges(t *testing.T) {
	for name, c := range map[string]struct {
		old, new            string
		code                int
		verdicts            [2]replay.Verdict
		delays              [2]int64 // -1은 null
		fewer, fewerOutside int
	}{
		"threshold": {"> 0.05", "> 0.2", exitProblem, [2]replay.Verdict{replay.Missed, replay.Same}, [2]int64{-1, 0}, 4, 3},
		"for":       {"for: 1m", "for: 10m", exitOK, [2]replay.Verdict{replay.Late, replay.Late}, [2]int64{540, 540}, 3, 3},
		"quiet":     {"> 0.05", "> 0.07", exitOK, [2]replay.Verdict{replay.Same, replay.Same}, [2]int64{0, 0}, 3, 3},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReplayRun(t, replayPrometheus(t), edited(t, replayRule, c.old, c.new))
			out := r.run(t, c.code)
			if verdicts, delays := replayDelays(out); len(out.Incidents) != 2 || verdicts != c.verdicts || delays != c.delays {
				t.Errorf("%+v", out.Incidents)
			}
			a := out.Alerts[0]
			if *a.Old.Total != 5 || *a.Old.OutsideIncident != 3 || *a.Fewer != c.fewer || *a.FewerOutside != c.fewerOutside {
				t.Errorf("옛 %d/%d 줄어듦 %d/%d", *a.Old.Total, *a.Old.OutsideIncident, *a.Fewer, *a.FewerOutside)
			}
			missed := int64(0)
			if c.code == exitProblem {
				missed = 1
			}
			span := oneSpan(t, r.spans)
			wantAttrs(t, span, map[string]any{"bot.ops_board.command": "alert-replay", "bot.ops_board.incidents": int64(2),
				"bot.ops_board.missed": missed, "bot.ops_board.undecided": int64(0), "bot.ops_board.alerts_undecided": int64(0),
				"bot.task_key": "alert-replay:" + out.OldRules + "/" + out.NewRules, "bot.rule_id": nil})
		})
	}
}

// 지표가 남아 있지 않은 기간의 장애와 울림은 0이 아니라 null이고 종료 코드는 3이다.
func TestReplayBeforeRetention(t *testing.T) {
	r := newReplayRun(t, replayPrometheus(t), edited(t, replayRule, "for: 1m", "for: 10m"))
	writeFile(t, r.incidents, edited(t, replayIncidents, `start: "2026-12-20T03:00:00Z", end: "2026-12-20T03:30:00Z"`,
		`start: "2026-12-19T23:50:00Z", end: "2026-12-20T00:20:00Z"`))
	out := r.run(t, exitUndecidable, "--from", "2026-12-19T23:00:00Z")
	if got := out.Incidents[0]; got.Verdict != replay.Undecided || got.Reason != replay.ReasonNoData || got.New != nil {
		t.Errorf("%+v", got)
	}
	if got := out.Incidents[1]; got.Verdict != replay.Late {
		t.Errorf("%+v", got)
	}
	if a := out.Alerts[0]; a.Old.Total != nil || a.New.Total != nil || a.Fewer != nil || a.FewerOutside != nil {
		t.Errorf("%+v", a)
	}
	wantAttrs(t, oneSpan(t, r.spans), map[string]any{"bot.execution_status": "undecidable",
		"bot.ops_board.undecided": int64(1), "bot.ops_board.alerts_undecided": int64(1)})
}

func TestReplayWithoutIncidentTime(t *testing.T) {
	r := newReplayRun(t, replayPrometheus(t), edited(t, replayRule, "> 0.05", "> 0.07"))
	writeFile(t, r.incidents, edited(t, replayIncidents, `, end: "2026-12-20T03:30:00Z"`, ""))
	got := runAt(t, now, r.args()...)
	if got.code != exitUndecidable || !strings.Contains(got.stdout, `"reason":"no_time"`) ||
		!strings.Contains(got.stdout, `"fewer":3`) || !strings.Contains(got.stdout, `"fewer_outside_incident":null`) {
		t.Errorf("%+v", got)
	}
}

// 조회가 실패하면 결과를 내지 않는다. 옛 Prometheus에는 parse_query가 없다.
func TestAlertReplayQueryFailure(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	r := newReplayRun(t, srv.URL, replayRule)
	if got := runAt(t, now, r.args()...); got.code != exitFail || got.stdout != "" || !strings.Contains(got.stderr, "http_404") {
		t.Errorf("%+v", got)
	}
	wantAttrs(t, oneSpan(t, r.spans), map[string]any{"bot.execution_status": "failure"})
}

func TestAlertReplayUsage(t *testing.T) {
	r := newReplayRun(t, "http://127.0.0.1:1", replayRule)
	missing := filepath.Join(t.TempDir(), "no.yaml")
	for name, more := range map[string][]string{
		"no_prometheus":  {"--prometheus", ""},
		"bad_url":        {"--prometheus", "ftp://x"},
		"no_old":         {"--old", missing},
		"no_new":         {"--new", missing},
		"no_incidents":   {"--incidents", missing},
		"other_file":     {"--incidents", r.old},
		"changed_record": {"--new", file(t, "record.yaml", replayRule+"      - {record: x, expr: y}\n")},
		"no_from":        {"--from", ""},
		"reversed":       {"--from", "2026-12-20T06:00:00Z"},
		"future":         {"--to", now.Add(time.Hour).Format(time.RFC3339)},
		"interval":       {"--interval", "1500ms"},
		"timeout":        {"--timeout", "0s"},
		"trigger":        {"--trigger", "nope"},
		"positional":     {"extra"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := runAt(t, now, r.args(more...)...); got.code != exitUsage || got.stdout != "" || got.stderr == "" {
				t.Errorf("%+v", got)
			}
		})
	}
	if _, err := os.Stat(r.spans); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("실행 전 오류에 span이 남음: %v", err)
	}
}
