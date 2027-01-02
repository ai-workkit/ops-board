package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newDeployCompare는 now보다 두 시간 앞에 생긴 ReplicaSet 하나와 창마다 요청 total건을 내는 Prometheus의 인자를 만든다.
// fail이 든 식은 500이다.
func newDeployCompare(t *testing.T, total int, fail string) (args func(more ...string) []string, spans string) {
	t.Helper()
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expr := r.URL.Query().Get("query")
		labels, value := `{}`, total
		switch {
		case fail != "" && strings.Contains(expr, fail):
			w.WriteHeader(http.StatusInternalServerError)
			return
		case strings.HasPrefix(expr, "kube_replicaset_owner"):
			labels = `{"replicaset":"demo-shop-1"}`
		case strings.HasPrefix(expr, "kube_replicaset_created"):
			labels, value = `{"replicaset":"demo-shop-1"}`, int(now.Add(-2*time.Hour).Unix())
		case strings.Contains(expr, "status_code="):
			value = 0
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":%s,"value":[%s,"%d"]}]}}`,
			labels, r.URL.Query().Get("time"), value)
	}))
	t.Cleanup(prom.Close)
	spans = filepath.Join(t.TempDir(), "spans.jsonl")
	return func(more ...string) []string {
		return append([]string{"deploy-compare", "--deployment", "demo/demo-shop", "--rules", "../../rules/card.yaml",
			"--burn-rules", burnRuleFile, "--prometheus", prom.URL, "--spans-out", spans,
			"--bot-version", "test", "--trigger", "human", "--data-scope", "internal"}, more...)
	}, spans
}

func TestDeployCompareCommand(t *testing.T) {
	for name, c := range map[string]struct {
		total               int
		fail                string
		more                []string
		want, stderr        string
		ok, unknown, failed int64
	}{
		"list":    {total: 500, want: `"deploys":[{"name":"demo-shop-1","created_at":"2026-12-21T22:30:00Z"}],"note":"rollback_not_shown"}`},
		"compare": {total: 500, more: []string{"--replicaset", "demo-shop-1"}, want: `"window":"1h0m0s"`, ok: 4},
		"few":     {total: 5, more: []string{"--replicaset", "demo-shop-1"}, want: `"reason":"few_requests","requests":5,"bad_ratio":null`, unknown: 4},
		"early":   {total: 500, more: []string{"--replicaset", "demo-shop-1", "--window", "3h"}, want: `"reason":"too_early"`, ok: 2, unknown: 2},
		"failed": {total: 500, fail: "_bucket", more: []string{"--replicaset", "demo-shop-1"}, want: `"status":"failed","reason":"http_500"`,
			stderr: "demo-shop-latency 2026-12-21T21:30:00Z~2026-12-21T22:30:00Z 조회 실패: http_500", ok: 2, failed: 2},
	} {
		t.Run(name, func(t *testing.T) {
			args, path := newDeployCompare(t, c.total, c.fail)
			got := runAt(t, now.Add(20*time.Second), args(c.more...)...)
			if got.code != exitOK || !strings.Contains(got.stdout, c.want) || !strings.Contains(got.stderr, c.stderr) {
				t.Fatalf("%+v", got)
			}
			s := oneSpan(t, path)
			if err := s.Validate(nil); err != nil {
				t.Fatal(err)
			}
			wantAttrs(t, s, map[string]any{"bot.execution_status": "success", "bot.task_key": "deploy-compare:2026-12-22T00:30:00Z",
				"bot.rule_id": "alert-card", "bot.ops_board.command": "deploy-compare", "bot.ops_board.deploys": int64(1),
				"bot.ops_board.windows_ok": c.ok, "bot.ops_board.windows_unknown": c.unknown, "bot.ops_board.windows_failed": c.failed})
		})
	}
}

func TestDeployCompareCommandFailures(t *testing.T) {
	args, path := newDeployCompare(t, 500, "")
	for name, more := range map[string][]string{
		"no_deployment":  {"--deployment", ""},
		"no_namespace":   {"--deployment", "demo-shop"},
		"no_window":      {"--window", "0s"},
		"part_of_second": {"--window", "1500ms"},
		"bad_rule":       {"--rules", burnRuleFile},
		"bad_burn_rule":  {"--burn-rules", ruleFile},
		"bad_prometheus": {"--prometheus", "prom:9090"},
		"bad_trigger":    {"--trigger", "cron"},
		"bad_timeout":    {"--timeout", "0s"},
		"positional":     {"extra"},
	} {
		if got := runAt(t, now, args(more...)...); got.code != exitUsage || got.stdout != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if len(spans(t, path)) != 0 {
		t.Error("실행 전 오류에 span")
	}
	for name, more := range map[string][]string{
		"다른 배포":         {"--deployment", "demo/other"},
		"없는 ReplicaSet": {"--replicaset", "demo-shop-2"},
	} {
		if got := runAt(t, now, args(more...)...); got.code != exitUsage || got.stdout != "" || !strings.Contains(got.stderr, "없는 배포") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	args, path = newDeployCompare(t, 500, "kube_replicaset_owner")
	if got := runAt(t, now, args()...); got.code != exitFail || got.stdout != "" {
		t.Errorf("목록 조회 실패: %+v", got)
	}
	wantAttrs(t, oneSpan(t, path), map[string]any{"bot.execution_status": "failure"})
}
