package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ai-workkit/ops-board/blockreport"
	"github.com/ai-workkit/ops-board/rules"
	"github.com/ai-workkit/ops-board/runrecord"
)

type blockRecordsOptions struct {
	runs, out string
	gateways  []gatewayFile
	timeout   time.Duration
}

// gatewayFile은 게이트웨이 이름과 그 차단 목록 파일이다.
type gatewayFile struct{ name, path string }

// addGateway는 <이름>=<파일> 인자를 더한다.
func (o *blockRecordsOptions) addGateway(s string) error {
	name, path, ok := strings.Cut(s, "=")
	switch {
	case !ok || path == "" || !rules.GatewayName.MatchString(name):
		return errors.New("<이름>=<파일>이어야 함")
	case slices.ContainsFunc(o.gateways, func(g gatewayFile) bool { return g.name == name }):
		return errors.New("같은 게이트웨이가 둘")
	}
	o.gateways = append(o.gateways, gatewayFile{name, path})
	return nil
}

func blockRecords(ctx context.Context, args []string, e env) int {
	var o blockRecordsOptions
	var rec recordFlags
	fs := flag.NewFlagSet("block-records", flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	fs.StringVar(&o.runs, "runs", "", "bot-approval과 bot-guard의 실행 기록 *.jsonl이 있는 디렉터리")
	fs.Func("gateway", "<게이트웨이 이름>=<bot-guard 차단 목록 파일>. 여러 번 줄 수 있다", o.addGateway)
	fs.StringVar(&o.out, "out", "", "기록 파일. 없으면 stdout")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "실행 상한")
	rec.register(fs)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 || o.runs == "" || o.timeout <= 0 || rec.missing() {
		_, _ = fmt.Fprintln(e.Stderr, usage)
		return exitUsage
	}
	run := rec.run("block-records")
	if err := runrecord.Check(run); err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	now := e.Now().Truncate(time.Second)
	run.TaskKey = "block-records:" + stamp(now.Truncate(time.Minute))
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	return recorded(ctx, e, run, rec.spansOut, o.out, func(ctx context.Context) (outcome, error) {
		res, err := runBlockRecords(ctx, o, now, e.Stderr)
		if err != nil {
			return outcome{code: exitFail}, err
		}
		return res, nil
	})
}

func runBlockRecords(ctx context.Context, o blockRecordsOptions, now time.Time, stderr io.Writer) (res outcome, err error) {
	runs, err := readBlockRuns(ctx, o.runs)
	if err != nil {
		return res, err
	}
	records := blockreport.Records{AsOf: now}
	if records.Proposals, err = runs.Proposals(); err != nil {
		return res, err
	}
	listed := 0
	for _, g := range o.gateways {
		list, err := loadBlocklist(g.path)
		if err != nil {
			return res, fmt.Errorf("게이트웨이 %s: %w", g.name, err)
		}
		listed += len(list)
		records.Gateways = append(records.Gateways, blockreport.Gateway{Name: g.name, ObservedAt: now, Rules: list})
	}
	if res.body, err = records.Encode(); err != nil {
		return res, err
	}
	executed := 0
	for _, p := range records.Proposals {
		if p.Execution != nil {
			executed++
		}
	}
	failed, unblocked := len(records.ReadbackFailed()), runs.Unblocked()
	if failed+unblocked > 0 {
		_, _ = fmt.Fprintf(stderr, "경고: 적용 확인 실패 %d, 사유를 알 수 없는 차단 해제 %d\n", failed, unblocked)
	}
	res.code = exitOK
	res.counts = map[string]int64{"proposals": int64(len(records.Proposals)), "executions": int64(executed),
		"readback_failed": int64(failed), "unblocked": int64(unblocked), "gateways": int64(len(records.Gateways)),
		"rules": int64(listed)}
	return res, nil
}

// readBlockRuns는 디렉터리의 실행 기록을 모두 읽는다. 읽는 사이 파일 이름이 바뀌면 처음부터 다시 읽는다.
func readBlockRuns(ctx context.Context, dir string) (*blockreport.Runs, error) {
	if err := isDir(dir); err != nil {
		return nil, fmt.Errorf("--runs: %w", err)
	}
	for range maxScans {
		runs := blockreport.NewRuns()
		err := scanOnce(ctx, dir, time.Time{}, runs.Read, os.Open)
		if errors.Is(err, errRotated) {
			continue
		}
		return runs, err
	}
	return nil, fmt.Errorf("%w: %d번 나열해도 같음", errRotated, maxScans)
}

func loadBlocklist(path string) ([]blockreport.Rule, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("차단 목록 파일: %w", err)
	}
	defer func() { _ = f.Close() }()
	return blockreport.LoadBlocklist(f)
}
