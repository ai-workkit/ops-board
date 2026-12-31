package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-workkit/ops-board/alert"
	"github.com/ai-workkit/ops-board/blockreport"
	"github.com/ai-workkit/ops-board/proposal"
	"github.com/ai-workkit/ops-board/rules"
	"github.com/ai-workkit/ops-board/runrecord"
)

const blockReportSchema = "ops-board.block_report.v1"

type blockReportOptions struct {
	week, records, alertsDB, rules, proposals, out string
	timeout                                        time.Duration
}

type blockReportOutput struct {
	Schema string `json:"schema"`
	Week   string `json:"week"`
	Rule   struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"rule"`
	blockreport.Report
}

type blockReportPlan struct {
	rule          rules.BlockReport
	from, to, now time.Time
}

func blockReport(ctx context.Context, args []string, e env) int {
	var o blockReportOptions
	var rec recordFlags
	fs := flag.NewFlagSet("block-report", flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	fs.StringVar(&o.week, "week", "", "보고할 ISO 주(2006-W01)")
	fs.StringVar(&o.records, "records", "", "ops-board.block_records.v1 파일")
	fs.StringVar(&o.alertsDB, "alerts-db", "", "알림 저장소 파일")
	fs.StringVar(&o.rules, "rules", "", "규칙 파일")
	fs.StringVar(&o.proposals, "proposals", "", "propose block의 --out-dir. 온톨로지가 새 ID를 붙인 제안의 짝을 찾는 데 쓴다")
	fs.StringVar(&o.out, "out", "", "결과 파일. 없으면 stdout")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "실행 상한")
	rec.register(fs)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 || o.week == "" || o.records == "" || o.alertsDB == "" || o.rules == "" || o.timeout <= 0 || rec.missing() {
		_, _ = fmt.Fprintln(e.Stderr, usage)
		return exitUsage
	}
	p, err := prepareBlockReport(o, e.Now())
	if err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	run := rec.run("block-report")
	if err := runrecord.Check(run); err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	run.TaskKey, run.RuleID, run.RuleVersion = "block-report:"+o.week, p.rule.ID, p.rule.Version
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	return recorded(ctx, e, run, rec.spansOut, o.out, func(ctx context.Context) (outcome, error) {
		res, err := runBlockReport(ctx, o, p, e.Stderr)
		if err != nil {
			return outcome{code: exitFail}, err
		}
		return res, nil
	})
}

// prepareBlockReport의 오류는 모두 인자나 규칙 파일의 오류다.
func prepareBlockReport(o blockReportOptions, now time.Time) (p blockReportPlan, err error) {
	f, err := os.Open(o.rules)
	if err != nil {
		return p, fmt.Errorf("규칙 파일: %w", err)
	}
	defer func() { _ = f.Close() }()
	if p.rule, err = rules.LoadBlockReport(f); err != nil {
		return p, err
	}
	p.now = now
	p.from, p.to, err = p.rule.Week(o.week, now)
	return p, err
}

func runBlockReport(ctx context.Context, o blockReportOptions, p blockReportPlan, stderr io.Writer) (res outcome, err error) {
	records, err := loadBlockRecords(o.records)
	if err != nil {
		return res, err
	}
	// 잘못 준 경로가 제안 0건의 보고가 되지 않게, 파일을 만들거나 스키마를 올리지 않고 연다.
	store, err := alert.OpenReadOnly(ctx, o.alertsDB)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	proposed, err := store.BlockProposals(ctx, p.from, p.to)
	if err != nil {
		return res, err
	}
	contents, err := blockContents(o.proposals, proposed)
	if err != nil {
		return res, err
	}
	out := blockReportOutput{Schema: blockReportSchema, Week: o.week}
	out.Rule.ID, out.Rule.Version = p.rule.ID, p.rule.Version
	out.Report, err = blockreport.Build(blockreport.Input{From: p.from, To: p.to, Now: p.now,
		ExpiryGrace: p.rule.ExpiryGrace, Proposed: proposed, Contents: contents, Records: records})
	if err != nil {
		return res, err
	}
	missing, unlinked := len(out.MissingInRecords), len(out.UnknownInRecords)
	failed, unknown := out.Execution.ReadbackFailed, out.Execution.ReadbackUnknown
	if missing+unlinked+failed+unknown+len(out.Overdue) > 0 {
		_, _ = fmt.Fprintf(stderr, "경고: 기록에 없는 제안 %d, 기록과 짝을 모르는 제안 %d, 적용 확인 실패 %d, 확인하지 않은 적용 %d, 만료 지난 규칙 %d\n",
			missing, unlinked, failed, unknown, len(out.Overdue))
	}
	if res.body, err = encode(out); err != nil {
		return res, err
	}
	res.code = exitOK
	res.counts = map[string]int64{
		"proposed": int64(out.Proposed), "missing": int64(missing), "unlinked": int64(unlinked),
		"approved": int64(out.Approval.Approved), "unapproved": int64(out.Approval.Unapproved),
		"apply_failed": int64(out.Execution.ApplyFailed), "readback_failed": int64(failed),
		"readback_unknown": int64(unknown), "wrong_blocks": int64(out.WrongBlocks), "overdue": int64(len(out.Overdue)),
	}
	return res, nil
}

// blockContents는 dir에 있는 제안 문서의 해시를 읽는다. 문서가 없는 제안은 빼고, 다른 내용의 문서는 오류다.
func blockContents(dir string, proposed []alert.BlockProposal) (map[string]string, error) {
	if dir == "" {
		return nil, nil
	}
	if err := isDir(dir); err != nil {
		return nil, fmt.Errorf("--proposals: %w", err)
	}
	out := map[string]string{}
	for _, p := range proposed {
		data, err := os.ReadFile(filepath.Join(dir, p.ID+".json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("제안 문서: %w", err)
		}
		var doc struct {
			ID         string `json:"id"`
			ActionType string `json:"action_type"`
			Reason     string `json:"reason"`
			Params     struct {
				CIDR string `json:"cidr"`
			} `json:"params"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("제안 문서 %s: %w", p.ID, err)
		}
		if doc.ID != p.ID || doc.ActionType != proposal.ActionBlock || doc.Params.CIDR != p.CIDR || doc.Reason == "" {
			return nil, fmt.Errorf("제안 문서 %s가 알림 저장소의 제안과 다름", p.ID)
		}
		out[p.ID] = blockreport.ContentSHA256(doc.Params.CIDR, doc.Reason)
	}
	return out, nil
}

func loadBlockRecords(path string) (blockreport.Records, error) {
	f, err := os.Open(path)
	if err != nil {
		return blockreport.Records{}, fmt.Errorf("records 파일: %w", err)
	}
	defer func() { _ = f.Close() }()
	return blockreport.Load(f)
}
