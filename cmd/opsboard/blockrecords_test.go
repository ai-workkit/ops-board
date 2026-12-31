package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/blockreport"
)

const (
	recordAction = `{\"action\":\"block_ip\",\"target\":\"203.0.113.7/32\",\"reason\":\"planted-reason\"}`
	recordHead   = `","bot.version":"1","bot.data_scope":"internal","bot.trigger":"human","bot.proposed_action":"` + recordAction + `",`
)

// proposedRun은 bot-approval의 제출, executedRun은 bot-guard의 실행 기록 한 줄이다.
func proposedRun(id string, at time.Time) string {
	return `{"attrs":{"bot.id":"bot-approval` + recordHead + `"bot.task_key":"` + id + `","bot.event":"proposed",` +
		`"bot.execution_status":"success","bot.approval_status":"pending"},"start":"` + stamp(at) + `","end":"` + stamp(at) + `"}` + "\n"
}

func executedRun(id, status, category string, at time.Time) string {
	return `{"attrs":{"bot.id":"bot-guard` + recordHead + `"bot.task_key":"` + id + `","bot.proposal_id":"` + id + `",` +
		`"bot.approved_by":"planted-a,planted-b","bot.execution_status":"` + status + `","bot.category":"` + category + `",` +
		`"bot.approval_status":"approved"},"start":"` + stamp(at) + `","end":"` + stamp(at) + `"}` + "\n"
}

type recordsDir struct{ dir string }

func (r recordsDir) runs() string  { return filepath.Join(r.dir, "runs") }
func (r recordsDir) list() string  { return filepath.Join(r.dir, "blocklist.json") }
func (r recordsDir) out() string   { return filepath.Join(r.dir, "records.json") }
func (r recordsDir) spans() string { return filepath.Join(r.dir, "record-spans.jsonl") }

func newRecordsDir(t *testing.T, lines ...string) recordsDir {
	t.Helper()
	r := recordsDir{t.TempDir()}
	if err := os.Mkdir(r.runs(), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.runs(), "guard.jsonl"), strings.Join(lines, ""))
	writeFile(t, r.list(), `{"version":1,"entries":[{"cidr":"203.0.113.7/32","expires_at":1798423745,"proposal_id":"x"}]}`)
	return r
}

func (r recordsDir) args(more ...string) []string {
	return append([]string{"block-records", "--runs", r.runs(), "--gateway", "local-envoy=" + r.list(), "--out", r.out(),
		"--spans-out", r.spans(), "--bot-version", "test", "--trigger", "schedule", "--data-scope", "internal"}, more...)
}

func TestBlockRecordsCommand(t *testing.T) {
	unblock := strings.ReplaceAll(executedRun(blockReportID(1), "success", "readback_ok", blockAt), "block_ip", "unblock_ip")
	r := newRecordsDir(t, proposedRun(blockReportID(0), blockAt), executedRun(blockReportID(0), "failure", "readback_absent", blockAt),
		unblock, `{"attrs":{"bot.id":"bot-gu`)
	got := runAt(t, blockAt, r.args()...)
	if got.code != exitOK || !strings.Contains(got.stderr, "사유를 알 수 없는 차단 해제 1") {
		t.Fatalf("%+v", got)
	}
	data := readFile(t, r.out())
	records, err := blockreport.Load(strings.NewReader(string(data)))
	if err != nil || len(records.Proposals) != 1 || records.Proposals[0].WrongBlockAt != nil || len(records.ReadbackFailed()) != 1 ||
		len(records.Gateways) != 1 || records.Gateways[0].Name != "local-envoy" || len(records.Gateways[0].Rules) != 1 ||
		!records.AsOf.Equal(blockAt) || !records.Gateways[0].ObservedAt.Equal(blockAt) {
		t.Fatalf("%+v %v", records, err)
	}
	span := readFile(t, r.spans())
	for name, s := range map[string]string{"records": string(data), "stderr": got.stderr, "span": string(span)} {
		if strings.Contains(s, "planted") {
			t.Errorf("%s에 승인자나 이유: %s", name, s)
		}
	}
	wantAttrs(t, oneSpan(t, r.spans()), map[string]any{"bot.execution_status": "success", "bot.task_key": "block-records:2026-12-28T01:00:00Z",
		"bot.rule_id": nil, "bot.output_ref": outputRef(string(data)), "bot.ops_board.proposals": int64(1), "bot.ops_board.executions": int64(1),
		"bot.ops_board.readback_failed": int64(1), "bot.ops_board.unblocked": int64(1), "bot.ops_board.gateways": int64(1),
		"bot.ops_board.rules": int64(1)})
}

// 만든 파일을 block-report가 그대로 읽는다.
func TestBlockRecordsFeedsReport(t *testing.T) {
	d := newBlockReportDir(t, blockReportWeekStart.Add(time.Hour))
	r := newRecordsDir(t, proposedRun(blockReportID(0), blockAt), executedRun(blockReportID(0), "failure", "readback_mismatch", blockAt))
	if got := runAt(t, blockReportNow, r.args("--out", d.records())...); got.code != exitOK {
		t.Fatalf("%+v", got)
	}
	out, _ := d.report(t)
	if out.Proposed != 1 || len(out.MissingInRecords) != 0 || out.Execution.ReadbackFailed != 1 || len(out.Overdue) != 1 {
		t.Errorf("%+v", out)
	}
}

func TestBlockRecordsFailures(t *testing.T) {
	r := newRecordsDir(t, proposedRun(blockReportID(0), blockAt))
	writeFile(t, filepath.Join(r.dir, "bad.json"), `{"version":1,"entries":[{}]}`)
	empty := newRecordsDir(t)
	lost := newRecordsDir(t, executedRun(blockReportID(0), "success", "readback_ok", blockAt))
	for name, c := range map[string]struct {
		code int
		args []string
	}{
		"no_runs":         {exitUsage, r.args("--runs", "")},
		"extra":           {exitUsage, r.args("extra")},
		"gateway_no_path": {exitUsage, r.args("--gateway", "x")},
		"gateway_name":    {exitUsage, r.args("--gateway", "Bad_Name="+r.list())},
		"gateway_twice":   {exitUsage, r.args("--gateway", "local-envoy="+r.list())},
		"bad_trigger":     {exitUsage, r.args("--trigger", "x")},
		"missing_dir":     {exitFail, r.args("--runs", filepath.Join(r.dir, "no"))},
		"missing_list":    {exitFail, r.args("--gateway", "x="+filepath.Join(r.dir, "no"))},
		"bad_list":        {exitFail, r.args("--gateway", "x="+filepath.Join(r.dir, "bad.json"))},
		"empty_runs":      {exitFail, empty.args()},
		"no_submission":   {exitFail, lost.args()},
	} {
		t.Run(name, func(t *testing.T) {
			got := runAt(t, blockAt, c.args...)
			if got.code != c.code || got.stdout != "" || got.stderr == "" {
				t.Errorf("%+v", got)
			}
		})
	}
	for _, d := range []recordsDir{r, empty, lost} {
		if _, err := os.Stat(d.out()); !os.IsNotExist(err) {
			t.Errorf("기록 파일을 만듦: %v", err)
		}
	}
}

// records는 at에 만든 기록 파일을 b의 디렉터리에 둔다. failed는 readback이 실패한 제안이다.
func (b blockDir) records(t *testing.T, at time.Time, failed ...string) string {
	t.Helper()
	lines := []string{proposedRun(blockReportID(5), at.Add(-time.Minute)),
		executedRun(blockReportID(5), "undecidable", "settling", at.Add(-time.Minute))}
	for _, id := range failed {
		lines = append(lines, proposedRun(id, at.Add(-time.Minute)), executedRun(id, "failure", "readback_absent", at.Add(-time.Minute)))
	}
	r := newRecordsDir(t, lines...)
	if got := runAt(t, at, r.args()...); got.code != exitOK {
		t.Fatalf("%+v", got)
	}
	return r.out()
}

func TestProposeBlockStopsAfterReadbackFailure(t *testing.T) {
	b := newBlockDir(t)
	b.attack(t, "a.jsonl", blockAt, 0, attacker("203.0.113.7", 200), attacker("203.0.113.8", 150))
	failed := b.records(t, blockAt, blockReportID(1), blockReportID(2))
	for name, more := range map[string][]string{
		"none_checked": {"--records", failed},
		"one_checked":  {"--records", failed, "--readback-checked", blockReportID(1)},
	} {
		out, got := blockRun(t, blockAt, exitFail, b.args(more...))
		want := []string{blockReportID(1), blockReportID(2)}
		if name == "one_checked" {
			want = want[1:]
		}
		if out.Proposal != nil || out.Stopped == nil || out.Stopped.Reason != "readback_failed" ||
			strings.Join(out.Stopped.Proposals, ",") != strings.Join(want, ",") || out.Waiting != 2 || len(b.documents(t)) != 0 {
			t.Fatalf("%s: %+v", name, out)
		}
		// 멈춘 동안에도 판정과 알림은 계속한다.
		if len(out.Targets) != 2 || len(b.open(t)) != 2 || !strings.Contains(got.stderr, "차단 제안을 멈춤") {
			t.Errorf("%s: %+v %s", name, out, got.stderr)
		}
	}
	all := spans(t, b.spans())
	wantAttrs(t, all[0], map[string]any{"bot.execution_status": "failure", "bot.ops_board.stopped": int64(1),
		"bot.ops_board.proposed": int64(0), "bot.ops_board.targets": int64(2), "bot.proposed_action": nil})
	// 사람이 모두 확인하면 다시 낸다.
	out, _ := blockRun(t, blockAt, exitOK, b.args("--records", failed, "--readback-checked", blockReportID(1)+","+blockReportID(2)))
	if out.Stopped != nil || out.cidr() != "203.0.113.7/32" || len(b.documents(t)) != 1 {
		t.Errorf("%+v", out)
	}
}

// 온톨로지가 붙인 제안 ID도 멈추고, 확인하면 푼다.
func TestProposeBlockStopsOnOntologyID(t *testing.T) {
	const id = "p-0123456789abcdef0123456789abcdef"
	b := newBlockDir(t)
	b.attack(t, "a.jsonl", blockAt, 0, attacker("203.0.113.7", 200))
	failed := b.records(t, blockAt, id)
	out, _ := blockRun(t, blockAt, exitFail, b.args("--records", failed))
	if out.Proposal != nil || out.Stopped == nil || strings.Join(out.Stopped.Proposals, ",") != id {
		t.Fatalf("%+v", out)
	}
	if out, _ = blockRun(t, blockAt, exitOK, b.args("--records", failed, "--readback-checked", id)); out.Stopped != nil || out.Proposal == nil {
		t.Errorf("%+v", out)
	}
}

// 확인하지 않은 적용(settling)만 있으면 멈추지 않는다.
func TestProposeBlockRecordsWithoutFailure(t *testing.T) {
	b := newBlockDir(t)
	b.attack(t, "a.jsonl", blockAt, 0, attacker("203.0.113.7", 200))
	out, _ := blockRun(t, blockAt, exitOK, b.args("--records", b.records(t, blockAt.Add(-30*time.Minute))))
	if out.Stopped != nil || out.cidr() == "" {
		t.Errorf("%+v", out)
	}
	wantAttrs(t, oneSpan(t, b.spans()), map[string]any{"bot.ops_board.stopped": int64(0), "bot.ops_board.proposed": int64(1)})
}

// 적용 결과를 알 수 없으면 제안하지 않는다.
func TestProposeBlockUnusableRecords(t *testing.T) {
	b := newBlockDir(t)
	b.attack(t, "a.jsonl", blockAt, 0, attacker("203.0.113.7", 200))
	bad := filepath.Join(b.dir, "bad.json")
	writeFile(t, bad, `{"schema":"planted"}`)
	for name, c := range map[string]struct{ reason, path string }{
		"missing": {"records_unreadable", filepath.Join(b.dir, "no.json")},
		"broken":  {"records_unreadable", bad},
		"stale":   {"records_stale", b.records(t, blockAt.Add(-30*time.Minute-time.Second))},
		"future":  {"records_stale", b.records(t, blockAt.Add(time.Second))},
	} {
		t.Run(name, func(t *testing.T) {
			out, _ := blockRun(t, blockAt, exitFail, b.args("--records", c.path))
			if out.Proposal != nil || out.Stopped == nil || out.Stopped.Reason != c.reason || len(out.Stopped.Proposals) != 0 ||
				len(b.open(t)) != 1 || len(b.documents(t)) != 0 {
				t.Errorf("%+v", out)
			}
		})
	}
}

// 로그가 끊긴 실행도 멈춘 이유를 낸다.
func TestProposeBlockStoppedWithoutLogs(t *testing.T) {
	b := newBlockDir(t)
	out, _ := blockRun(t, blockAt, exitUndecidable, b.args("--records", b.records(t, blockAt, blockReportID(1))))
	if out.Stopped == nil || out.Stopped.Reason != "readback_failed" {
		t.Errorf("%+v", out)
	}
	wantAttrs(t, oneSpan(t, b.spans()), map[string]any{"bot.execution_status": "undecidable", "bot.ops_board.stopped": int64(1)})
}

func TestProposeBlockReadbackCheckedUsage(t *testing.T) {
	b := newBlockDir(t)
	b.attack(t, "a.jsonl", blockAt, 0, attacker("203.0.113.7", 200))
	records := b.records(t, blockAt, blockReportID(1))
	for name, more := range map[string][]string{
		"no_records": {"--readback-checked", blockReportID(1)},
		"short_id":   {"--records", records, "--readback-checked", "abc"},
		"empty_item": {"--records", records, "--readback-checked", blockReportID(1) + ","},
	} {
		if got := runAt(t, blockAt, b.args(more...)...); got.code != exitUsage || got.stdout != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
