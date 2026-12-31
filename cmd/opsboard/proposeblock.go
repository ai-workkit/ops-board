package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ai-workkit/bot-record/record"
	"github.com/ai-workkit/ops-board/alert"
	"github.com/ai-workkit/ops-board/block"
	"github.com/ai-workkit/ops-board/blockreport"
	"github.com/ai-workkit/ops-board/proposal"
	"github.com/ai-workkit/ops-board/rules"
	"github.com/ai-workkit/ops-board/runrecord"
)

const proposeBlockSchema = "ops-board.propose_block.v1"

type proposeBlockOptions struct {
	logs, rules, alertsDB, outDir, out string
	records                            string   // 비우면 적용 결과를 보지 않는다
	checked                            []string // 사람이 readback 실패를 확인한 제안 ID
	timeout                            time.Duration
}

// maxRecordsAge는 --records를 쓸 수 있는 기간이다. 승인을 기다릴 수 있는 시간과 같다.
const maxRecordsAge = block.ApprovalValid

// 새 제안을 멈춘 이유다.
const (
	stopReadbackFailed    = "readback_failed"
	stopRecordsUnreadable = "records_unreadable"
	stopRecordsStale      = "records_stale"
)

type outputBlockStop struct {
	Reason    string   `json:"reason"`
	Proposals []string `json:"proposals"` // readback이 실패한 제안의 ID
}

type proposeBlockOutput struct {
	Schema string `json:"schema"`
	AsOf   string `json:"as_of"`
	Window struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"window"`
	Rule struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"rule"`
	Records         int64                `json:"records"`
	LongPaths       int64                `json:"long_paths"`
	Dropped         map[block.Drop]int64 `json:"dropped"`
	Clients         int                  `json:"clients"`
	ClientsOverflow int64                `json:"clients_overflow"`
	Targets         []outputBlockTarget  `json:"targets"`
	Excluded        []outputBlockExclude `json:"excluded"`
	OverLimit       int                  `json:"over_limit"`
	CoolingDown     int                  `json:"cooling_down"`
	Waiting         int                  `json:"waiting"`
	DailyLimited    bool                 `json:"daily_limited"`
	Rejected        int                  `json:"rejected"`
	Stopped         *outputBlockStop     `json:"stopped"`  // 멈추지 않았으면 null
	Proposal        *proposal.Document   `json:"proposal"` // 낼 제안이 없으면 null
	Notices         []alert.Notice       `json:"notices"`
}

type outputBlockCount struct {
	CIDR     string `json:"cidr"`
	Check    string `json:"check"`
	Requests int64  `json:"requests"`
	Errors   int64  `json:"errors"`
}

type outputBlockTarget struct {
	outputBlockCount
	Alert string `json:"alert"`
}

type outputBlockExclude struct {
	outputBlockCount
	Reason string `json:"reason"`
}

func blockCount(t rules.BlockTarget) outputBlockCount {
	return outputBlockCount{CIDR: t.Prefix.String(), Check: t.Check, Requests: t.Count.Requests, Errors: t.Count.Errors}
}

func proposeBlock(ctx context.Context, args []string, e env) int {
	var o proposeBlockOptions
	var rec recordFlags
	fs := flag.NewFlagSet("propose block", flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	fs.StringVar(&o.logs, "logs", "", "게이트웨이 접근 로그 *.jsonl이 있는 디렉터리")
	fs.StringVar(&o.rules, "rules", "", "규칙 파일")
	fs.StringVar(&o.alertsDB, "alerts-db", "", "알림 저장소 파일. 없으면 만든다")
	fs.StringVar(&o.outDir, "out-dir", "", "제안 문서를 둘 디렉터리")
	fs.StringVar(&o.records, "records", "", "ops-board.block_records.v1 파일. 주면 readback 실패 뒤 제안을 멈춘다")
	fs.Func("readback-checked", "사람이 readback 실패를 확인한 제안 ID. 쉼표로 여럿", o.addChecked)
	fs.StringVar(&o.out, "out", "", "결과 파일. 없으면 stdout")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "실행 상한")
	rec.register(fs)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 || o.logs == "" || o.rules == "" || o.alertsDB == "" || o.outDir == "" || o.timeout <= 0 || rec.missing() ||
		len(o.checked) > 0 && o.records == "" {
		_, _ = fmt.Fprintln(e.Stderr, usage)
		return exitUsage
	}
	if rec.dataScope == "customer" {
		_, _ = fmt.Fprintln(e.Stderr, "고객 데이터로는 제안을 만들지 않음")
		return exitUsage
	}
	rule, err := loadBlockRule(o.rules)
	if err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	run := rec.run("propose-block")
	if err := runrecord.Check(run); err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	now := e.Now().Truncate(time.Second)
	_, to := rule.Range(now)
	run.TaskKey, run.RuleID, run.RuleVersion = "propose-block:"+stamp(to), rule.ID, rule.Version
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	return recorded(ctx, e, run, rec.spansOut, o.out, func(ctx context.Context) (outcome, error) {
		res, err := runProposeBlock(ctx, o, rule, now, e.Stderr)
		if err != nil {
			return outcome{code: exitFail}, err
		}
		return res, nil
	})
}

// addChecked는 쉼표로 나눈 제안 ID를 더한다.
func (o *proposeBlockOptions) addChecked(s string) error {
	for id := range strings.SplitSeq(s, ",") {
		if !blockreport.ProposalID.MatchString(id) {
			return errors.New("제안 ID는 p-<16진 32자>나 64자리 소문자 16진수")
		}
		o.checked = append(o.checked, id)
	}
	return nil
}

// blockStop은 새 제안을 멈춰야 하면 이유를 돌려준다. 적용 결과를 알 수 없는 기록 파일도 멈춘다.
func blockStop(o proposeBlockOptions, now time.Time, stderr io.Writer) *outputBlockStop {
	if o.records == "" {
		return nil
	}
	stop := &outputBlockStop{Proposals: []string{}}
	records, err := loadBlockRecords(o.records)
	switch {
	case err != nil:
		stop.Reason = stopRecordsUnreadable
		_, _ = fmt.Fprintf(stderr, "차단 제안을 멈춤: %v\n", err)
		return stop
	case records.AsOf.After(now) || now.Sub(records.AsOf) > maxRecordsAge:
		stop.Reason = stopRecordsStale
		_, _ = fmt.Fprintf(stderr, "차단 제안을 멈춤: 기록 파일의 as_of %s가 미래이거나 %s보다 오래됨\n", stamp(records.AsOf), maxRecordsAge)
		return stop
	}
	for _, id := range records.ReadbackFailed() {
		if !slices.Contains(o.checked, id) {
			stop.Proposals = append(stop.Proposals, id)
		}
	}
	if len(stop.Proposals) == 0 {
		return nil
	}
	stop.Reason = stopReadbackFailed
	_, _ = fmt.Fprintf(stderr, "차단 제안을 멈춤: 적용 확인에 실패한 제안 %s. 게이트웨이를 확인한 뒤 --readback-checked에 넣어야 다시 제안함\n",
		strings.Join(stop.Proposals, ", "))
	return stop
}

func loadBlockRule(path string) (rules.Block, error) {
	f, err := os.Open(path)
	if err != nil {
		return rules.Block{}, fmt.Errorf("규칙 파일: %w", err)
	}
	defer func() { _ = f.Close() }()
	return rules.LoadBlock(f)
}

// readAccessLogs는 [from, to)의 줄을 세어 돌려준다. 읽는 사이 파일 이름이 바뀌면 처음부터 다시 센다.
func readAccessLogs(ctx context.Context, dir string, rule rules.Block, from, to time.Time) (*block.Reader, *block.Window, error) {
	paths := make([]string, len(rule.Checks))
	for i, c := range rule.Checks {
		paths[i] = c.Path
	}
	for range maxScans {
		window := block.NewWindow(paths, rule.IPv4Prefix, rule.IPv6Prefix, rule.MaxClients)
		reader, err := block.NewReader(rule.Chain, from, to, window.Add)
		if err != nil {
			return nil, nil, err
		}
		err = scanOnce(ctx, dir, from, reader.Read, os.Open)
		if errors.Is(err, errRotated) {
			continue
		}
		return reader, window, err
	}
	return nil, nil, fmt.Errorf("%w: %d번 나열해도 같음", errRotated, maxScans)
}

// runProposeBlock은 판정을 알림에 반영하고 제안을 하나까지 고른다. 문서는 실행 기록과 결과를 쓴 뒤에 낸다.
func runProposeBlock(ctx context.Context, o proposeBlockOptions, rule rules.Block, now time.Time,
	stderr io.Writer) (res outcome, err error) {
	if err := isDir(o.logs); err != nil {
		return res, fmt.Errorf("--logs: %w", err)
	}
	from, to := rule.Range(now)
	reader, window, err := readAccessLogs(ctx, o.logs, rule, from, to)
	if err != nil {
		return res, err
	}
	clients := window.Clients()
	out := proposeBlockOutput{
		Schema: proposeBlockSchema, AsOf: stamp(now), Records: reader.Records, LongPaths: reader.LongPaths,
		Dropped: map[block.Drop]int64{}, Clients: len(clients), ClientsOverflow: window.Overflow,
		Targets: []outputBlockTarget{}, Excluded: []outputBlockExclude{}, Notices: []alert.Notice{},
	}
	out.Window.From, out.Window.To = stamp(from), stamp(to)
	out.Rule.ID, out.Rule.Version = rule.ID, rule.Version
	var dropped int64
	var reasons []string
	for _, d := range block.Drops() {
		n := reader.Dropped[d]
		out.Dropped[d] = n
		dropped += n
		if n > 0 {
			reasons = append(reasons, fmt.Sprintf("%s %d", d, n))
		}
	}
	if window.Overflow > 0 {
		reasons = append(reasons, fmt.Sprintf("clients_overflow %d", window.Overflow))
	}
	if len(reasons) > 0 {
		_, _ = fmt.Fprintf(stderr, "세지 못한 접근 로그: %s\n", strings.Join(reasons, ", "))
	}
	counts := map[string]int64{"records": reader.Records, "dropped": dropped, "clients": int64(len(clients)),
		"targets": 0, "excluded": 0, "over_limit": 0, "cooling_down": 0, "waiting": 0, "proposed": 0, "rejected": 0,
		"stopped": 0, "notices": 0}
	if out.Stopped = blockStop(o, now, stderr); out.Stopped != nil {
		counts["stopped"] = 1
	}
	// 로그가 끊긴 것과 정상 0건을 가를 수 없으므로 알림을 닫지 않는다.
	if reader.Records == 0 {
		res.code, res.counts = exitUndecidable, counts
		res.body, err = encode(out)
		return res, err
	}

	var eligible []rules.BlockTarget
	excluded, suspicious := 0, 0
	for _, t := range rule.Judge(clients) {
		if t.Exclude == "" {
			eligible = append(eligible, t)
			continue
		}
		excluded++
		if t.Exclude == rules.ExcludeProtected || t.Exclude == rules.ExcludeTrustedProxy {
			suspicious++
		}
		if len(out.Excluded) < rule.MaxTargets {
			out.Excluded = append(out.Excluded, outputBlockExclude{blockCount(t), t.Exclude})
		}
	}
	if suspicious > 0 {
		_, _ = fmt.Fprintf(stderr, "보호 대역이나 trusted_proxies와 겹친 대상 %d개. trusted_hops를 확인해야 함\n", suspicious)
	}
	alerted := eligible[:min(len(eligible), rule.MaxTargets)]
	out.OverLimit = len(eligible) - len(alerted)

	store, err := alert.Open(ctx, o.alertsDB)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	open, err := observeBlock(ctx, store, rule, eligible, alerted, now)
	if err != nil {
		return res, err
	}
	for _, t := range alerted {
		out.Targets = append(out.Targets, outputBlockTarget{blockCount(t),
			"alert:" + alert.Fingerprint(rule.ID, t.Prefix.String())})
	}
	due, err := store.Due(ctx, rule.ID)
	if err != nil {
		return res, err
	}
	out.Notices = append(out.Notices, due...)

	// 알림이 없는 대상은 제안의 근거가 없으므로 alerted에서만 고른다.
	ready, daily, err := readyBlocks(ctx, store, rule, alerted, now)
	if err != nil {
		return res, err
	}
	out.CoolingDown = len(alerted) - len(ready)
	res.code = exitOK
	var action *record.ProposedAction
	var mark alert.BlockProposal
	switch {
	case out.Stopped != nil:
		// 사람이 원인을 볼 때까지 실패로 남긴다.
		out.Waiting, res.code = len(ready), exitFail
	case daily >= rule.MaxPerDay:
		out.DailyLimited, out.Waiting = true, len(ready)
	case len(ready) > 0:
		out.Waiting = len(ready) - 1
		t := ready[0]
		cidr := t.Prefix.String()
		n, err := store.BlockProposalCount(ctx, rule.Gateway, cidr)
		if err != nil {
			return res, err
		}
		occurrence := open[cidr]
		doc, err := proposal.NewBlock(proposal.BlockRequest{
			Prefix: t.Prefix, TTL: rule.TTL, Gateway: rule.Gateway, Alert: occurrence, Seq: n + 1,
			Reason:     rule.Reason(t, from, to),
			NeverBlock: slices.Concat(rule.NeverBlock, rule.Chain.Proxies),
		}, now)
		switch {
		case errors.Is(err, proposal.ErrRejected):
			// 다음 대상으로 넘어가지 않는다. 사람이 원인을 본다.
			_, _ = fmt.Fprintln(stderr, err)
			out.Rejected, res.code = 1, exitFail
		case err != nil:
			return res, err
		default:
			out.Proposal = &doc
			action = &record.ProposedAction{Action: doc.ActionType, Target: cidr,
				Reason: rule.ID + "@" + rule.Version + " " + occurrence.Fingerprint}
			mark = alert.BlockProposal{Gateway: rule.Gateway, CIDR: cidr, Seq: n + 1, ID: doc.ID,
				Fingerprint: occurrence.Fingerprint, Number: occurrence.Number, TTL: rule.TTL, At: now}
		}
	}

	if res.body, err = encode(out); err != nil {
		return res, err
	}
	if out.Proposal != nil {
		counts["proposed"] = 1
	}
	maps.Copy(counts, map[string]int64{"targets": int64(len(out.Targets)), "excluded": int64(excluded),
		"over_limit": int64(out.OverLimit), "cooling_down": int64(out.CoolingDown), "waiting": int64(out.Waiting),
		"rejected": int64(out.Rejected), "notices": int64(len(out.Notices))})
	res.counts, res.proposed = counts, action
	doc, notices := out.Proposal, out.Notices
	if doc != nil {
		res.prepare = prepareIn(o.outDir, *doc)
	}
	if doc != nil || len(notices) > 0 {
		res.after = func(ctx context.Context) error {
			if doc != nil {
				if err := markBlockProposed(ctx, o.alertsDB, mark); err != nil {
					return err
				}
			}
			return markNotified(ctx, o.alertsDB, notices, now)
		}
	}
	return res, nil
}

// observeBlock은 alerted를 열고, 이번 대상(상한을 넘은 것 포함)이 아닌 열린 발생을 닫는다.
// 돌려주는 것은 대상 cidr의 열린 발생이다.
func observeBlock(ctx context.Context, store *alert.Store, rule rules.Block, eligible, alerted []rules.BlockTarget,
	now time.Time) (map[string]alert.Occurrence, error) {
	before, err := openBlocks(ctx, store, rule.ID, now)
	if err != nil {
		return nil, err
	}
	signals := make([]alert.Signal, 0, len(alerted)+len(before))
	for _, t := range alerted {
		signals = append(signals, alert.Signal{RuleID: rule.ID, RuleVersion: rule.Version, Subject: t.Prefix.String(),
			State: alert.Firing, Severity: alert.Severity(rule.Severity), Code: t.Check})
	}
	current := map[string]bool{}
	for _, t := range eligible {
		current[t.Prefix.String()] = true
	}
	for _, subject := range slices.Sorted(maps.Keys(before)) {
		if !current[subject] {
			signals = append(signals, alert.Signal{RuleID: rule.ID, Subject: subject, State: alert.OK})
		}
	}
	if err := store.Observe(ctx, signals, now); err != nil {
		return nil, err
	}
	return openBlocks(ctx, store, rule.ID, now)
}

// openBlocks는 이 규칙의 열린 발생을 대상별로 돌려준다.
func openBlocks(ctx context.Context, store *alert.Store, ruleID string, now time.Time) (map[string]alert.Occurrence, error) {
	all, err := store.Occurrences(ctx, now, now.Add(time.Second))
	if err != nil {
		return nil, err
	}
	out := map[string]alert.Occurrence{}
	for _, o := range all {
		if o.RuleID == ruleID && o.ResolvedAt.IsZero() {
			out[o.Subject] = o
		}
	}
	return out, nil
}

// readyBlocks는 같은 게이트웨이의 cooldown 안 제안과 겹치지 않는 대상과, 지난 24시간의 제안 수를 돌려준다.
func readyBlocks(ctx context.Context, store *alert.Store, rule rules.Block, targets []rules.BlockTarget,
	now time.Time) (ready []rules.BlockTarget, daily int, err error) {
	dayAgo, cooled := now.Add(-24*time.Hour), now.Add(-rule.Cooldown)
	since := dayAgo
	if cooled.Before(since) {
		since = cooled
	}
	// 시계가 뒤로 간 뒤에도 앞 제안을 세도록 끝을 두지 않는다.
	past, err := store.BlockProposals(ctx, since, now.AddDate(100, 0, 0))
	if err != nil {
		return nil, 0, err
	}
	var recent []netip.Prefix
	for _, p := range past {
		if p.At.After(dayAgo) {
			daily++
		}
		if p.Gateway != rule.Gateway || !p.At.After(cooled) {
			continue
		}
		prefix, err := netip.ParsePrefix(p.CIDR)
		if err != nil {
			return nil, 0, fmt.Errorf("저장한 차단 제안의 cidr: %w", err)
		}
		recent = append(recent, prefix)
	}
	for _, t := range targets {
		if !block.Overlaps(recent, t.Prefix) {
			ready = append(ready, t)
		}
	}
	return ready, daily, nil
}

// markBlockProposed는 문서를 낸 뒤 저장소에 남긴다. 남기지 못하면 다음 실행이 같은 ID로 다시 낸다.
func markBlockProposed(ctx context.Context, alertsDB string, mark alert.BlockProposal) (err error) {
	store, err := alert.Open(ctx, alertsDB)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return store.MarkBlockProposed(ctx, mark)
}
