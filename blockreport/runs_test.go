package blockreport

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	runID    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherID  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	blockIP  = `{\"action\":\"block_ip\",\"target\":\"203.0.113.7/32\",\"reason\":\"planted-reason\"}`
	unblock  = `{\"action\":\"unblock_ip\",\"target\":\"203.0.113.7/32\",\"reason\":\"planted-reason\"}`
	proposed = "2026-12-28T01:01:00Z"
	claimed  = "2026-12-28T01:09:05Z"
)

// approvalLine은 bot-approval의 사건, guardLine은 bot-guard 실행기의 기록 한 줄이다.
func approvalLine(id, event, action, approver, at string) string {
	by := ""
	if approver != "" {
		by = `"bot.approved_by":"` + approver + `",`
	}
	return `{"attrs":{"bot.id":"bot-approval","bot.version":"1","bot.task_key":"` + id + `","bot.data_scope":"internal",` +
		`"bot.proposed_action":"` + action + `",` + by + `"bot.event":"` + event + `","bot.approvals":1,"bot.trigger":"human",` +
		`"bot.execution_status":"success","bot.approval_status":"pending"},"start":"` + at + `","end":"` + at + `"}` + "\n"
}

func guardLine(id, action, status, category, start string) string {
	return `{"attrs":{"bot.id":"bot-guard","bot.version":"0.1.0","bot.task_key":"` + id + `","bot.data_scope":"internal",` +
		`"bot.proposed_action":"` + action + `","bot.approved_by":"planted-a,planted-b","bot.trigger":"human",` +
		`"bot.proposal_id":"` + id + `","bot.execution_status":"` + status + `","bot.category":"` + category + `",` +
		`"bot.approval_status":"approved"},"start":"` + start + `","end":"2026-12-28T01:20:00Z"}` + "\n"
}

func submitted(id string) string { return approvalLine(id, "proposed", blockIP, "", proposed) }

func readRuns(t *testing.T, parts ...string) (*Runs, []Proposal) {
	t.Helper()
	r := NewRuns()
	for _, p := range parts {
		if err := r.Read(t.Context(), strings.NewReader(p)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.Proposals()
	if err != nil {
		t.Fatal(err)
	}
	return r, got
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRunsApprovals(t *testing.T) {
	second := approvalLine(runID, "approval", blockIP, "planted-b", "2026-12-28T01:09:00Z")
	_, got := readRuns(t, second+submitted(runID)+
		approvalLine(runID, "approval", blockIP, "planted-a", "2026-12-28T01:04:00Z")+
		// 같은 사람의 두 번째 승인과 다시 온 같은 줄은 한 번만 센다.
		approvalLine(runID, "approval", blockIP, "planted-a", "2026-12-28T01:05:00Z")+second+
		approvalLine(runID, "signed", blockIP, "planted-b", "2026-12-28T01:09:01Z"))
	want := []time.Time{at(t, "2026-12-28T01:04:00Z"), at(t, "2026-12-28T01:09:00Z")}
	if len(got) != 1 || got[0].ID != runID || !got[0].SubmittedAt.Equal(at(t, proposed)) ||
		!slices.EqualFunc(got[0].ApprovedAt, want, time.Time.Equal) || got[0].Execution != nil || got[0].WrongBlockAt != nil {
		t.Fatalf("%+v", got)
	}
}

// 승인과 실행의 기록에 있는 ID는 제안 문서의 ID가 아니라 온톨로지가 접수하며 붙인 ID다.
func TestRunsOntologyID(t *testing.T) {
	const id = "p-0123456789abcdef0123456789abcdef"
	_, got := readRuns(t, submitted(id)+guardLine(id, blockIP, "success", "readback_ok", claimed))
	if len(got) != 1 || got[0].ID != id || got[0].Execution == nil {
		t.Fatalf("%+v", got)
	}
	for _, bad := range []string{"p-", "p-0123", "p-0123456789ABCDEF0123456789abcdef", "0123456789abcdef0123456789abcdef", id + "0", "x" + id} {
		if err := NewRuns().Read(t.Context(), strings.NewReader(submitted(bad))); !errors.Is(err, ErrBadRuns) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestRunsExecution(t *testing.T) {
	yes, no := true, false
	for name, c := range map[string]struct {
		status, category, result string
		readback                 *bool
	}{
		"readback_ok":           {"success", "readback_ok", "applied", &yes},
		"human_applied":         {"success", "human", "applied", nil},
		"readback_absent":       {"failure", "readback_absent", "applied", &no},
		"readback_mismatch":     {"failure", "readback_mismatch", "applied", &no},
		"check_failed":          {"failure", "check_failed", "failed", nil},
		"expired_before_call":   {"failure", "expired_before_call", "failed", nil},
		"not_applied":           {"failure", "not_applied", "failed", nil},
		"human_failed":          {"failure", "human", "failed", nil},
		"settling":              {"undecidable", "settling", "applied", nil},
		"readback_undetermined": {"undecidable", "readback_undetermined", "applied", nil},
		"no_reader":             {"undecidable", "no_reader", "applied", nil},
		"no_handler":            {"undecidable", "no_handler", "applied", nil},
		"interrupted":           {"undecidable", "interrupted", "applied", nil},
		"envelope_unverifiable": {"undecidable", "envelope_unverifiable", "applied", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, got := readRuns(t, submitted(runID)+guardLine(runID, blockIP, c.status, c.category, claimed))
			if len(got) != 1 || got[0].Execution == nil {
				t.Fatalf("%+v", got)
			}
			e := *got[0].Execution
			if !e.StartedAt.Equal(at(t, claimed)) || e.Result != c.result || (e.ReadbackOK == nil) != (c.readback == nil) ||
				e.ReadbackOK != nil && *e.ReadbackOK != *c.readback {
				t.Errorf("%+v", e)
			}
		})
	}
}

// reconcile이 다시 낸 확정 기록은 파일을 읽은 순서와 무관하게 미확인 기록을 대신한다.
func TestRunsReconcileReplacesUnknown(t *testing.T) {
	unknown := guardLine(runID, blockIP, "undecidable", "settling", claimed)
	final := guardLine(runID, blockIP, "failure", "readback_absent", claimed)
	for name, parts := range map[string][]string{
		"unknown_first": {submitted(runID), unknown, final},
		"final_first":   {final + final, unknown, submitted(runID)},
	} {
		t.Run(name, func(t *testing.T) {
			_, got := readRuns(t, parts...)
			if e := got[0].Execution; e == nil || e.ReadbackOK == nil || *e.ReadbackOK {
				t.Errorf("%+v", e)
			}
		})
	}
}

func TestRunsSkips(t *testing.T) {
	refused := strings.Replace(guardLine(runID, blockIP, "failure", "x", claimed), `"bot.category":"x"`, `"bot.refusal":"expired"`, 1)
	unverified := strings.Replace(refused, `"bot.proposed_action":"`+blockIP+`",`, "", 1)
	cleanup := strings.Replace(guardLine("cleanup:gw", blockIP, "success", "cleanup", claimed), `"bot.proposed_action":"`+blockIP+`",`, "", 1)
	issue := strings.ReplaceAll(blockIP, "block_ip", "create_issue")
	other := strings.Replace(guardLine("t", blockIP, "success", "x", claimed), "bot-guard", "ops-board", 1)
	r, got := readRuns(t, submitted(runID)+refused+unverified+cleanup+other+"\n"+
		approvalLine("issue-1", "proposed", issue, "", proposed)+guardLine("issue-1", issue, "success", "readback_ok", claimed))
	if len(got) != 1 || got[0].Execution != nil || r.Unblocked() != 0 {
		t.Fatalf("%+v %d", got, r.Unblocked())
	}
}

// 해제 기록에는 사유가 없다. 오차단으로도 아닌 것으로도 적지 않고 수만 돌려준다.
func TestRunsUnblocked(t *testing.T) {
	line := guardLine(otherID, unblock, "success", "readback_ok", claimed)
	r, got := readRuns(t, submitted(runID)+line+line+guardLine(runID+"x", unblock, "failure", "check_failed", claimed))
	if len(got) != 1 || got[0].WrongBlockAt != nil || r.Unblocked() != 1 {
		t.Fatalf("%+v %d", got, r.Unblocked())
	}
}

func TestRunsReject(t *testing.T) {
	line := guardLine(runID, blockIP, "success", "readback_ok", claimed)
	for name, text := range map[string]string{
		"not_json":              "planted-garbage\n",
		"unknown_field":         strings.Replace(line, `"start"`, `"planted-field":1,"start"`, 1),
		"duplicate_key":         strings.Replace(line, `"bot.category"`, `"bot.category":"readback_absent","bot.category"`, 1),
		"no_start":              strings.Replace(line, `"start":"`+claimed+`",`, "", 1),
		"no_status":             strings.Replace(line, `"bot.execution_status":"success",`, "", 1),
		"no_action":             strings.Replace(line, `"bot.proposed_action":"`+blockIP+`",`, "", 1),
		"no_event":              strings.Replace(submitted(runID), `"bot.event":"proposed",`, "", 1),
		"unknown_event":         approvalLine(runID, "planted-event", blockIP, "", proposed),
		"executed_elsewhere":    approvalLine(runID, "executed", blockIP, "planted-a", proposed),
		"no_approver":           approvalLine(runID, "approval", blockIP, "", proposed),
		"bad_id":                submitted("planted-id"),
		"unknown_category":      guardLine(runID, blockIP, "success", "planted-code", claimed),
		"category_of_other":     guardLine(runID, blockIP, "success", "readback_absent", claimed),
		"line_too_long":         `{"attrs":"` + strings.Repeat("a", maxRunLine) + "\"}\n",
		"two_submissions":       approvalLine(runID, "proposed", blockIP, "", claimed),
		"two_executions":        line + guardLine(runID, blockIP, "success", "readback_ok", "2026-12-28T01:09:06Z"),
		"conflicting_verdicts":  line + guardLine(runID, blockIP, "failure", "readback_absent", claimed),
		"empty":                 "",
		"other_bots_only":       strings.Replace(line, "bot-guard", "ops-board", 1),
		"execution_no_proposal": line,
		"approval_no_proposal":  approvalLine(runID, "approval", blockIP, "planted-a", proposed),
	} {
		t.Run(name, func(t *testing.T) {
			// 제출 기록을 먼저 넣어 빠진 제출이 다른 이유를 가리지 않게 한다.
			if name != "empty" && name != "other_bots_only" && !strings.HasSuffix(name, "_no_proposal") {
				text = submitted(runID) + text
			}
			r := NewRuns()
			err := r.Read(t.Context(), strings.NewReader(text))
			if err == nil {
				_, err = r.Proposals()
			}
			if !errors.Is(err, ErrBadRuns) || strings.Contains(err.Error(), "planted") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestLoadBlocklist(t *testing.T) {
	got, err := LoadBlocklist(strings.NewReader(`{"version":1,"entries":[
		{"cidr":"2001:db8::/64","expires_at":1798423745,"proposal_id":"x"},{"cidr":"203.0.113.7/32","expires_at":1798423745,"proposal_id":"y"}]}`))
	if err != nil || len(got) != 2 || got[1].CIDR.String() != "203.0.113.7/32" || got[0].ExpiresAt == nil ||
		got[0].ExpiresAt.Unix() != 1798423745 {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := LoadBlocklist(strings.NewReader(`{"version":1,"entries":[]}`)); err != nil || len(got) != 0 {
		t.Errorf("%+v %v", got, err)
	}
	entry := func(s string) string { return `{"version":1,"entries":[` + s + `]}` }
	for name, text := range map[string]string{
		"empty":          "",
		"version":        `{"version":2,"entries":[]}`,
		"no_entries":     `{"version":1}`,
		"null_entries":   `{"version":1,"entries":null}`,
		"unknown_field":  entry(`{"cidr":"203.0.113.7/32","expires_at":1,"proposal_id":"x","by":"y"}`),
		"duplicate_key":  entry(`{"cidr":"203.0.113.7/32","expires_at":1,"expires_at":2,"proposal_id":"x"}`),
		"no_expiry":      entry(`{"cidr":"203.0.113.7/32","expires_at":0,"proposal_id":"x"}`),
		"missing_expiry": entry(`{"cidr":"203.0.113.7/32","proposal_id":"x"}`),
		"far_expiry":     entry(`{"cidr":"203.0.113.7/32","expires_at":9223372036854775807,"proposal_id":"x"}`),
		"host_bits":      entry(`{"cidr":"203.0.113.7/24","expires_at":1,"proposal_id":"x"}`),
		"not_cidr":       entry(`{"cidr":"203.0.113.7","expires_at":1,"proposal_id":"x"}`),
		"too_large":      `{"version":1,"entries":[]}` + strings.Repeat(" ", maxBlocklist),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadBlocklist(strings.NewReader(text)); !errors.Is(err, ErrBadBlocklist) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	_, proposals := readRuns(t, submitted(otherID)+submitted(runID)+guardLine(runID, blockIP, "failure", "readback_absent", claimed)+
		approvalLine(runID, "approval", blockIP, "planted-a", "2026-12-28T01:04:00Z"))
	list := func(cidrs ...string) (out []Rule) {
		for _, c := range cidrs {
			one, err := LoadBlocklist(strings.NewReader(`{"version":1,"entries":[{"cidr":"` + c + `","expires_at":1798423745,"proposal_id":"x"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, one...)
		}
		return out
	}
	observed := at(t, "2027-01-04T00:30:00Z")
	in := Records{AsOf: observed, Proposals: proposals, Gateways: []Gateway{
		{Name: "z", ObservedAt: observed}, {Name: "a", ObservedAt: observed, Rules: list("2001:db8::/64", "203.0.113.7/32")}}}
	first, err := in.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(first, []byte("planted")) {
		t.Errorf("승인자나 이유가 있음: %s", first)
	}
	want := `{"schema":"ops-board.block_records.v1","as_of":"2027-01-04T00:30:00Z","proposals":[` +
		`{"id":"` + runID + `","submitted_at":"2026-12-28T01:01:00Z","approved_at":["2026-12-28T01:04:00Z"],` +
		`"execution":{"started_at":"2026-12-28T01:09:05Z","result":"applied","readback_ok":false},"wrong_block_at":null},` +
		`{"id":"` + otherID + `","submitted_at":"2026-12-28T01:01:00Z","approved_at":[],"execution":null,"wrong_block_at":null}],` +
		`"gateways":[{"name":"a","observed_at":"2027-01-04T00:30:00Z","rules":[{"cidr":"203.0.113.7/32","expires_at":"2026-12-28T02:09:05Z"},` +
		`{"cidr":"2001:db8::/64","expires_at":"2026-12-28T02:09:05Z"}]},{"name":"z","observed_at":"2027-01-04T00:30:00Z","rules":[]}]}` + "\n"
	if string(first) != want {
		t.Errorf("got  %s\nwant %s", first, want)
	}
	out, err := Load(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := out.Encode(); err != nil || !bytes.Equal(first, again) {
		t.Errorf("%s %v", again, err)
	}
	if failed := out.ReadbackFailed(); !slices.Equal(failed, []string{runID}) {
		t.Errorf("%v", failed)
	}
	// Load가 거부하는 기록은 내지 않는다.
	in.Proposals[0].ApprovedAt = []time.Time{at(t, "2026-12-28T01:00:00Z")}
	if _, err := in.Encode(); !errors.Is(err, ErrBadRecords) {
		t.Errorf("err = %v", err)
	}
}
