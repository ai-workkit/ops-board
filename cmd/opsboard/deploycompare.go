package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ai-workkit/ops-board/card"
	"github.com/ai-workkit/ops-board/metrics"
	"github.com/ai-workkit/ops-board/runrecord"
)

func deployCompare(ctx context.Context, args []string, e env) int {
	var deployment, rulesPath, burnRules, prometheus, out string
	var choice card.DeployChoice
	var timeout time.Duration
	var rec recordFlags
	fs := flag.NewFlagSet("deploy-compare", flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	fs.StringVar(&deployment, "deployment", "", "카드 규칙에 있는 <네임스페이스>/<이름>")
	fs.StringVar(&choice.ReplicaSet, "replicaset", "", "비교할 배포의 ReplicaSet. 없으면 배포 목록만 냄")
	fs.DurationVar(&choice.Window, "window", time.Hour, "앞뒤 창 하나의 길이. 초 단위")
	fs.StringVar(&rulesPath, "rules", "", "카드 규칙 파일")
	fs.StringVar(&burnRules, "burn-rules", "", "번레이트 규칙 파일")
	fs.StringVar(&prometheus, "prometheus", "", "Prometheus 주소")
	fs.StringVar(&out, "out", "", "결과 파일. 없으면 stdout")
	fs.DurationVar(&timeout, "timeout", 10*time.Minute, "실행 상한")
	rec.register(fs)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	choice.Namespace, choice.Deployment, _ = strings.Cut(deployment, "/")
	if fs.NArg() > 0 || choice.Namespace == "" || choice.Deployment == "" || choice.Window < time.Second || choice.Window%time.Second != 0 ||
		rulesPath == "" || burnRules == "" || prometheus == "" || timeout <= 0 || rec.missing() {
		_, _ = fmt.Fprintln(e.Stderr, usage)
		return exitUsage
	}
	rule, err := loadCardRule(rulesPath)
	if err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	burnRule, err := loadBurnRule(burnRules)
	if err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	q, err := metrics.NewPrometheus(prometheus, e.Getenv("OPSBOARD_PROMETHEUS_TOKEN"), nil)
	if err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	run := rec.run("deploy-compare")
	if err := runrecord.Check(run); err != nil {
		_, _ = fmt.Fprintln(e.Stderr, err)
		return exitUsage
	}
	now := e.Now().Truncate(time.Second)
	// 배포의 이름은 실행 기록에 넣지 않는다.
	run.TaskKey = "deploy-compare:" + stamp(now.Truncate(time.Minute))
	run.RuleID, run.RuleVersion = rule.ID, rule.Version
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return recorded(ctx, e, run, rec.spansOut, out, func(ctx context.Context) (outcome, error) {
		c, err := card.CompareDeploy(ctx, q, rule, burnRule, choice, now)
		if errors.Is(err, card.ErrUnknownDeploy) {
			return outcome{code: exitUsage}, err
		}
		if err != nil {
			return outcome{code: exitFail}, err
		}
		return buildDeployCompare(c, e.Stderr)
	})
}

// buildDeployCompare는 비교를 결과로 만든다. 창의 조회 실패는 stderr에 경고하고 종료 코드는 0이다.
func buildDeployCompare(c card.DeployCompare, stderr io.Writer) (outcome, error) {
	counts := map[string]int64{"deploys": int64(len(c.Deploys)), "windows_ok": 0, "windows_unknown": 0, "windows_failed": 0}
	if c.Compare != nil {
		for _, s := range c.Compare.SLOs {
			for _, w := range []card.Window{s.Before, s.After} {
				counts["windows_"+string(w.Status)]++
				if w.Status == card.Failed {
					_, _ = fmt.Fprintf(stderr, "경고: %s %s~%s 조회 실패: %s\n", s.SLO, w.From, w.To, w.Reason)
				}
			}
		}
	}
	body, err := encode(c)
	if err != nil {
		return outcome{code: exitFail}, err
	}
	return outcome{code: exitOK, body: body, counts: counts}, nil
}
