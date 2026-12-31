package blockreport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/ai-workkit/bot-record/record"
)

// maxRunLine은 실행 기록 한 줄의 상한이다.
const maxRunLine = 1 << 20

// ErrBadRuns는 해석할 수 없거나 빠진 것이 있는 실행 기록이다. 줄의 내용은 오류에 넣지 않는다.
var ErrBadRuns = errors.New("blockreport: 쓸 수 없는 실행 기록")

const (
	approvalBot = "bot-approval"
	guardBot    = "bot-guard"

	attrEvent      = "bot.event"       // bot-approval의 사건
	attrProposalID = "bot.proposal_id" // bot-guard가 실행한 제안
	attrRefusal    = "bot.refusal"     // bot-guard가 실행하지 않은 이유

	actionBlock   = "block_ip"
	actionUnblock = "unblock_ip"

	statusUndecidable = "undecidable"
)

type verdict struct{ status, category string }

type mapped struct {
	result   string
	readback *bool
}

// verdicts는 bot-guard의 상태와 이유 코드를 execution으로 옮기는 표다. 표에 없는 조합은 오류다.
// result는 변경 호출의 결과다. 사람이 확정한 것(human)은 다시 읽은 것이 아니라 readback_ok가 null이다.
var verdicts = func() map[verdict]mapped {
	yes, no := true, false
	return map[verdict]mapped{
		{"success", "readback_ok"}:                   {resultApplied, &yes},
		{"success", "human"}:                         {resultApplied, nil},
		{"failure", "readback_absent"}:               {resultApplied, &no},
		{"failure", "readback_mismatch"}:             {resultApplied, &no},
		{"failure", "check_failed"}:                  {resultFailed, nil},
		{"failure", "expired_before_call"}:           {resultFailed, nil},
		{"failure", "not_applied"}:                   {resultFailed, nil},
		{"failure", "human"}:                         {resultFailed, nil},
		{statusUndecidable, "settling"}:              {resultApplied, nil},
		{statusUndecidable, "readback_undetermined"}: {resultApplied, nil},
		{statusUndecidable, "no_reader"}:             {resultApplied, nil},
		{statusUndecidable, "no_handler"}:            {resultApplied, nil},
		{statusUndecidable, "interrupted"}:           {resultApplied, nil},
		{statusUndecidable, "envelope_unverifiable"}: {resultApplied, nil},
	}
}()

// execution은 확정했는지를 함께 가진 실행이다.
type execution struct {
	Execution
	final bool
}

type history struct {
	submitted time.Time
	content   string               // 온톨로지가 ID를 붙인 제안의 대상과 이유의 해시
	approved  map[string]time.Time // 승인자별 첫 승인. 세는 데만 쓰고 내지 않는다
	execution *execution
}

// Runs는 bot-approval과 bot-guard의 record.Run 줄에서 block_ip 제안의 기록을 모은다. NewRuns로 만든다.
type Runs struct {
	lines     int // bot-approval과 bot-guard의 줄 수
	byID      map[string]*history
	unblocked map[string]bool
}

// NewRuns는 빈 Runs를 만든다.
func NewRuns() *Runs {
	return &Runs{byID: map[string]*history{}, unblocked: map[string]bool{}}
}

// Read는 JSON Lines를 읽어 더한다. 다른 봇과 다른 액션의 줄은 건너뛴다. 줄의 순서는 결과를 바꾸지 않는다.
func (r *Runs) Read(ctx context.Context, rd io.Reader) error {
	lines := bufio.NewScanner(rd)
	lines.Buffer(make([]byte, 0, 64<<10), maxRunLine)
	n := 0
	for lines.Scan() {
		n++
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := r.add(line); err != nil {
			return fmt.Errorf("%w: %d번째 줄: %w", ErrBadRuns, n, err)
		}
	}
	if err := lines.Err(); errors.Is(err, bufio.ErrTooLong) {
		return fmt.Errorf("%w: %d번째 줄이 %d바이트를 넘음", ErrBadRuns, n+1, maxRunLine)
	} else if err != nil {
		return fmt.Errorf("blockreport: 실행 기록 읽기: %w", err)
	}
	return nil
}

func (r *Runs) add(line []byte) error {
	// DecodeRun은 중복 키를 받아 마지막 값만 남긴다.
	if !jsontext.Value(line).IsValid() {
		return errors.New("JSON이 아니거나 키가 중복됨")
	}
	run, err := record.DecodeRun(bytes.NewReader(line))
	if err != nil {
		return errors.New("record.Run이 아님")
	}
	bot := text(run, record.BotID)
	if bot != approvalBot && bot != guardBot {
		return nil
	}
	if err := run.Validate(nil); err != nil {
		return errors.New("record.Run 검사에 걸림")
	}
	r.lines++
	refused := text(run, attrRefusal) != ""
	if bot == guardBot && (refused || text(run, record.Category) == "cleanup") {
		return nil
	}
	action, err := record.ParseAction(text(run, record.ProposedActionKey))
	if err != nil {
		return fmt.Errorf("%s가 없거나 형식이 다름", record.ProposedActionKey)
	}
	switch {
	case bot == guardBot && action.Action == actionUnblock:
		if text(run, record.ExecutionStatus) == "success" {
			r.unblocked[text(run, attrProposalID)] = true
		}
		return nil
	case action.Action != actionBlock:
		return nil
	case bot == guardBot:
		return r.addExecution(run)
	}
	return r.addApproval(run, ContentSHA256(action.Target, action.Reason))
}

func text(run record.Run, key string) string {
	s, _ := run.Attrs[key].(string)
	return s
}

func (r *Runs) history(id string) (*history, error) {
	if !ProposalID.MatchString(id) {
		return nil, errors.New("제안 ID의 형식이 아님")
	}
	h, ok := r.byID[id]
	if !ok {
		h = &history{approved: map[string]time.Time{}}
		r.byID[id] = h
	}
	return h, nil
}

func (r *Runs) addApproval(run record.Run, content string) error {
	h, err := r.history(text(run, record.TaskKey))
	if err != nil {
		return err
	}
	switch text(run, attrEvent) {
	case "proposed":
		if !h.submitted.IsZero() && !h.submitted.Equal(run.End) {
			return errors.New("한 제안의 제출이 둘")
		}
		h.submitted = run.End
		if ontologyID.MatchString(text(run, record.TaskKey)) {
			h.content = content
		}
	case "approval":
		by := text(run, record.ApprovedBy)
		if by == "" {
			return errors.New("승인자가 없는 승인")
		}
		if at, ok := h.approved[by]; !ok || run.End.Before(at) {
			h.approved[by] = run.End
		}
	case "signed", "failed", "rejected", "refused":
		// 실행 결과는 bot-guard의 기록에서 받는다.
	default:
		// executed는 bot-guard를 거치지 않은 실행이라 readback이 없다.
		return fmt.Errorf("받지 않는 %s", attrEvent)
	}
	return nil
}

func (r *Runs) addExecution(run record.Run) error {
	h, err := r.history(text(run, attrProposalID))
	if err != nil {
		return err
	}
	status := text(run, record.ExecutionStatus)
	m, ok := verdicts[verdict{status, text(run, record.Category)}]
	if !ok {
		return errors.New("모르는 실행 상태와 이유 코드")
	}
	next := execution{Execution{run.Start, m.result, m.readback}, status != statusUndecidable}
	before := h.execution
	switch {
	case before == nil:
	case !before.StartedAt.Equal(next.StartedAt):
		return errors.New("한 제안의 실행이 둘")
	case before.final && next.final && !sameOutcome(before.Execution, next.Execution):
		return errors.New("한 실행의 확정 기록이 서로 다름")
	case before.final:
		return nil
	}
	h.execution = &next
	return nil
}

func sameOutcome(a, b Execution) bool {
	return a.Result == b.Result && (a.ReadbackOK == nil) == (b.ReadbackOK == nil) &&
		(a.ReadbackOK == nil || *a.ReadbackOK == *b.ReadbackOK)
}

// Proposals는 모은 제안을 ID 순으로 돌려준다. 제출 기록이 없는 승인이나 실행은 빠뜨리지 않고 오류로 알린다.
// 두 봇의 줄이 하나도 없으면 기록이 끊긴 것과 제안 0건을 가를 수 없어 오류다.
func (r *Runs) Proposals() ([]Proposal, error) {
	if r.lines == 0 {
		return nil, fmt.Errorf("%w: %s, %s의 줄이 없음", ErrBadRuns, approvalBot, guardBot)
	}
	out := make([]Proposal, 0, len(r.byID))
	for _, id := range slices.Sorted(maps.Keys(r.byID)) {
		h := r.byID[id]
		if h.submitted.IsZero() {
			return nil, fmt.Errorf("%w: 제안 %s의 제출 기록이 없음", ErrBadRuns, id)
		}
		p := Proposal{ID: id, SubmittedAt: h.submitted, ApprovedAt: slices.SortedFunc(maps.Values(h.approved), time.Time.Compare),
			ContentSHA256: h.content}
		if h.execution != nil {
			p.Execution = &h.execution.Execution
		}
		out = append(out, p)
	}
	return out, nil
}

// Unblocked는 실행된 unblock_ip 수다. 실행 기록에 사유가 없어 오차단인지 가르지 못한다.
func (r *Runs) Unblocked() int { return len(r.unblocked) }
