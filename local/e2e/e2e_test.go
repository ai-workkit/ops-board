//go:build e2e

// Package e2e는 제안 문서가 승인을 거쳐 한 번만 실행되는지 실제 실행 파일로 확인한다. local/e2e.sh가 부른다.
package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workkit/ops-board/blockreport"
)

const (
	gateway = "local-envoy"          // rules/block.yaml
	repo    = "ai-workkit/ops-board" // rules/issue-targets.yaml. 가짜 GitHub에만 있다
)

// 요청자 alice는 봇에게 제안을 시킨 사람이고 bob과 carol은 두 액션의 승인자다.
const (
	alice = "U0001"
	bob   = "U0002"
	carol = "U0003"
)

func TestApprovalToExecution(t *testing.T) {
	s := start(t)
	blocked, unwanted := s.proposeBlock(t, "203.0.113.7"), s.proposeBlock(t, "203.0.113.8")
	wanted, declined := s.proposeIssue(t, "GET", "/orders/{id}"), s.proposeIssue(t, "GET", "/items")
	s.seed(t, blocked, unwanted, wanted, declined)

	t.Run("block_approved", func(t *testing.T) {
		p := s.submit(t, blocked)
		s.execute(t, 0)
		s.click(t, p, bob, approve).want(t, "recorded", "")
		s.click(t, p, bob, approve).want(t, "refused", "duplicate_click")
		s.execute(t, 0)
		s.click(t, p, carol, approve).want(t, "signed", "")
		s.click(t, p, carol, approve).wantClosed(t)
		s.execute(t, 1)
		s.execute(t, 0)
		s.click(t, p, bob, approve).wantClosed(t)
		s.execute(t, 0)
		s.want(t, p, "executed", totals{executions: 1, blocks: 1})
	})
	t.Run("block_rejected", func(t *testing.T) {
		p := s.submit(t, unwanted)
		s.click(t, p, bob, approve).want(t, "recorded", "")
		s.click(t, p, carol, reject).want(t, "rejected", "")
		s.click(t, p, carol, approve).wantClosed(t)
		s.execute(t, 0)
		s.want(t, p, "rejected", totals{executions: 1, blocks: 1})
	})
	t.Run("issue_approved", func(t *testing.T) {
		p := s.submit(t, wanted)
		s.click(t, p, alice, approve).want(t, "refused", "self_approval")
		s.execute(t, 0)
		// 같은 카드를 한꺼번에 세 번 누른다.
		var answers [3]answer
		var clicks sync.WaitGroup
		for i, user := range []string{bob, bob, carol} {
			clicks.Go(func() { answers[i] = s.click(t, p, user, approve) })
		}
		clicks.Wait()
		signed := 0
		for _, a := range answers {
			if a.Outcome == "signed" {
				signed++
			} else {
				a.wantClosed(t)
			}
		}
		if signed != 1 {
			t.Errorf("승인 문서를 낸 클릭 %d개: %+v", signed, answers)
		}
		s.execute(t, 1)
		s.execute(t, 0)
		s.want(t, p, "executed", totals{executions: 2, blocks: 1, issues: 1})
		s.wantIssue(t, wanted)
	})
	t.Run("issue_rejected", func(t *testing.T) {
		p := s.submit(t, declined)
		s.click(t, p, bob, reject).want(t, "rejected", "")
		s.click(t, p, bob, approve).wantClosed(t)
		s.execute(t, 0)
		s.want(t, p, "rejected", totals{executions: 2, blocks: 1, issues: 1})
	})
	// 게이트와 실행기가 남긴 기록에서 차단 기록을 만든다.
	t.Run("block_records", func(t *testing.T) {
		s.gate.stop(t) // 남은 span을 내보낸다
		s.writeApprovalRuns(t)
		out := s.opsboard(t, "block-records", "--runs", s.path("runs"), "--gateway", gateway+"="+s.blocklist())
		var got struct {
			Proposals []struct {
				ID         string
				Content    string      `json:"content_sha256"`
				ApprovedAt []time.Time `json:"approved_at"`
				Execution  *struct {
					Result     string
					ReadbackOK *bool `json:"readback_ok"`
				}
			}
			Gateways []struct{ Rules []struct{ CIDR string } }
		}
		decode(t, out, &got)
		if len(got.Proposals) != 2 || len(got.Gateways) != 1 || len(got.Gateways[0].Rules) != 1 || got.Gateways[0].Rules[0].CIDR != "203.0.113.7/32" {
			t.Fatalf("%s", out)
		}
		for _, p := range got.Proposals {
			// 온톨로지와 게이트를 거쳐도 제안 문서와 짝을 찾을 수 있다.
			for _, d := range []*document{blocked, unwanted} {
				var params struct{ CIDR string }
				decode(t, d.Params, &params)
				if (d.proposal == p.ID) != (p.Content == blockreport.ContentSHA256(params.CIDR, d.Reason)) {
					t.Errorf("제안 %s와 문서 %s의 짝이 다름", p.ID, d.ID)
				}
			}
			switch p.ID {
			case blocked.proposal:
				if len(p.ApprovedAt) != 2 || p.Execution == nil || p.Execution.Result != "applied" || p.Execution.ReadbackOK == nil || !*p.Execution.ReadbackOK {
					t.Errorf("승인한 차단: %s", out)
				}
			case unwanted.proposal:
				if len(p.ApprovedAt) != 1 || p.Execution != nil {
					t.Errorf("거절한 차단: %s", out)
				}
			default:
				t.Errorf("모르는 제안 %q", p.ID)
			}
		}
	})
}

// document는 opsboard가 --out-dir에 낸 제안 하나다.
type document struct {
	ID          string          `json:"id"`
	ActionType  string          `json:"action_type"`
	Params      json.RawMessage `json:"params"`
	Reason      string          `json:"reason"`
	Evidence    []string        `json:"evidence_refs"`
	Attachments []struct {
		Name string `json:"name"`
	} `json:"attachments"`

	proposal string // 온톨로지가 접수하며 붙인 ID
}

func (d *document) param(t *testing.T, name string) string {
	t.Helper()
	var params map[string]any
	decode(t, d.Params, &params)
	v, _ := params[name].(string)
	return v
}

// proposed는 명령의 결과에 든 제안의 문서를 읽는다.
func (s *stack) proposed(t *testing.T, out []byte) *document {
	t.Helper()
	var result struct{ Proposal *struct{ ID string } }
	decode(t, out, &result)
	if result.Proposal == nil {
		t.Fatalf("제안이 없음: %s", out)
	}
	data, err := os.ReadFile(filepath.Join(s.proposals(), result.Proposal.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	d := &document{}
	decode(t, data, d)
	return d
}

// proposeBlock은 attacker의 합성 접근 로그를 판정해 차단 제안을 낸다.
func (s *stack) proposeBlock(t *testing.T, attacker string) *document {
	t.Helper()
	logs := t.TempDir()
	// 판정하는 창은 지금보다 grace(30초) 앞선 분에 끝난다.
	end := time.Now().Add(-30 * time.Second).Truncate(time.Minute)
	s.run(t, "accessgen", "--out", filepath.Join(logs, "access.jsonl"), "--attacker", attacker, "--end", end.UTC().Format(time.RFC3339))
	d := s.proposed(t, s.opsboard(t, "propose", "block", "--logs", logs, "--rules", "../../rules/block.yaml",
		"--alerts-db", filepath.Join(logs, "alerts.db"), "--out-dir", s.proposals()))
	if got := d.param(t, "cidr"); got != attacker+"/32" {
		t.Fatalf("제안한 대역 %q", got)
	}
	return d
}

// proposeIssue는 느린 후보 하나를 만들고 alice가 고른 것으로 이슈 제안을 낸다.
func (s *stack) proposeIssue(t *testing.T, method, route string) *document {
	t.Helper()
	db := filepath.Join(t.TempDir(), "candidates.db")
	return s.proposed(t, s.opsboard(t, "propose", "issue", "--state-db", db, "--targets", "../../rules/issue-targets.yaml",
		"--fingerprint", slowCandidate(t, db, method, route), "--by", "person:alice", "--out-dir", s.proposals()))
}

// totals는 지금까지 바깥에 남은 것의 수다.
type totals struct{ executions, blocks, issues int }

// want는 온톨로지의 제안 상태와, 온톨로지·게이트웨이·이슈 추적기에 남은 실행의 수를 본다.
func (s *stack) want(t *testing.T, p *submission, status string, want totals) {
	t.Helper()
	// 게이트는 결정을 클릭의 답과 따로 보낸다.
	query := "SELECT status FROM obj_proposal WHERE id = 'proposal:" + p.id + "'"
	got := ""
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if got = s.sql(t, query); got == status {
			break
		}
	}
	if got != status {
		t.Errorf("온톨로지의 제안 상태 %q, 기대값 %q", got, status)
	}
	var list struct{ Entries []json.RawMessage }
	data, err := os.ReadFile(s.blocklist())
	if err != nil {
		t.Fatal(err)
	}
	decode(t, data, &list)
	if now := (totals{s.count(t, "obj_execution"), len(list.Entries), len(s.github.all())}); now != want {
		t.Errorf("남은 실행 %+v, 기대값 %+v", now, want)
	}
	if n := s.count(t, "obj_ip_block"); n != want.blocks {
		t.Errorf("온톨로지의 차단 %d개, 기대값 %d", n, want.blocks)
	}
}

// wantIssue는 만든 이슈가 제안 문서의 제목과 본문인지 본다.
func (s *stack) wantIssue(t *testing.T, d *document) {
	t.Helper()
	body, err := os.ReadFile(s.attachment(d, "body.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range s.github.all() {
		if i.Title != d.param(t, "title") || !strings.HasPrefix(i.Body, strings.TrimRight(string(body), "\n")) {
			t.Errorf("만든 이슈 %+v", i)
		}
	}
}
