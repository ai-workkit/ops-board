package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ai-workkit/ops-board/metrics"
	"github.com/ai-workkit/ops-board/replay"
	"github.com/ai-workkit/ops-board/runrecord"
)

const alertReplayOutputSchema = "ops-board.alert_replay.v1"

type alertReplayOutput struct {
	Schema   string `json:"schema"`
	From     string `json:"from"`
	To       string `json:"to"`
	OldRules string `json:"old_rules_version"`
	NewRules string `json:"new_rules_version"`
	replay.Result
}

func alertReplay(ctx context.Context, args []string, e env) int {
	var prometheus, before, after, incidentFile, fromText, toText, out string
	var interval, timeout time.Duration
	var rec recordFlags
	fs := flag.NewFlagSet("alert-replay", flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	fs.StringVar(&prometheus, "prometheus", "", "Prometheus 주소")
	fs.StringVar(&before, "old", "", "옛 Prometheus 규칙 파일")
	fs.StringVar(&after, "new", "", "새 Prometheus 규칙 파일")
	fs.StringVar(&incidentFile, "incidents", "", "장애 기록 파일")
	fs.StringVar(&fromText, "from", "", "재생할 기간의 시작(RFC3339)")
	fs.StringVar(&toText, "to", "", "재생할 기간의 끝(RFC3339)")
	fs.DurationVar(&interval, "interval", time.Minute, "그룹에 interval이 없을 때의 평가 간격")
	fs.StringVar(&out, "out", "", "결과 파일. 없으면 stdout")
	fs.DurationVar(&timeout, "timeout", 10*time.Minute, "실행 상한")
	rec.register(fs)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	from, fromErr := time.Parse(time.RFC3339, fromText)
	to, toErr := time.Parse(time.RFC3339, toText)
	if fs.NArg() > 0 || prometheus == "" || before == "" || after == "" || incidentFile == "" || fromErr != nil || toErr != nil ||
		!from.Before(to) || to.After(e.Now()) || interval < time.Second || interval%time.Second != 0 || timeout <= 0 || rec.missing() {
		_, _ = fmt.Fprintln(e.Stderr, usage)
		return exitUsage
	}
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	usageError := func(err error) int {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	loadRules := func(r io.Reader) (replay.RuleFile, error) { return replay.LoadRules(r, interval) }
	oldRules, err := loadFile(before, loadRules)
	if err != nil {
		return usageError(err)
	}
	newRules, err := loadFile(after, loadRules)
	if err != nil {
		return usageError(err)
	}
	incidents, err := loadFile(incidentFile, replay.LoadIncidents)
	if err != nil {
		return usageError(err)
	}
	if err := replay.Check(oldRules, newRules, incidents); err != nil {
		return usageError(err)
	}
	engine, err := metrics.NewPrometheus(prometheus, e.Getenv("OPSBOARD_PROMETHEUS_TOKEN"), nil)
	if err != nil {
		return usageError(err)
	}
	run := rec.run("alert-replay")
	if err := runrecord.Check(run); err != nil {
		return usageError(err)
	}
	run.TaskKey = "alert-replay:" + oldRules.Version + "/" + newRules.Version
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return recorded(ctx, e, run, rec.spansOut, out, func(ctx context.Context) (outcome, error) {
		res, err := replay.Compare(ctx, engine, oldRules, newRules, incidents, from, to)
		if err != nil {
			return outcome{code: exitFail}, err
		}
		body, err := encode(alertReplayOutput{Schema: alertReplayOutputSchema, From: stamp(from), To: stamp(to),
			OldRules: oldRules.Version, NewRules: newRules.Version, Result: res})
		if err != nil {
			return outcome{code: exitFail}, err
		}
		return alertReplayOutcome(res, body), nil
	})
}

// alertReplayOutcome은 새로 놓친 장애가 있으면 확인하지 못한 것이 섞여 있어도 문제를 찾은 것으로 본다.
func alertReplayOutcome(res replay.Result, body []byte) outcome {
	verdicts := map[replay.Verdict]int64{}
	for _, i := range res.Incidents {
		verdicts[i.Verdict]++
	}
	var unknown int64
	for _, a := range res.Alerts {
		if a.Fewer == nil || a.FewerOutside == nil {
			unknown++
		}
	}
	out := outcome{code: exitOK, body: body, counts: map[string]int64{
		"incidents": int64(len(res.Incidents)), "missed": verdicts[replay.Missed], "late": verdicts[replay.Late],
		"undecided": verdicts[replay.Undecided], "alerts": int64(len(res.Alerts)), "alerts_undecided": unknown,
	}}
	switch {
	case verdicts[replay.Missed] > 0:
		out.code = exitProblem
	case verdicts[replay.Undecided] > 0 || unknown > 0:
		out.code = exitUndecidable
	}
	return out
}

func loadFile[T any](path string, load func(io.Reader) (T, error)) (T, error) {
	f, err := os.Open(path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = f.Close() }()
	v, err := load(f)
	if err != nil {
		return v, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}
