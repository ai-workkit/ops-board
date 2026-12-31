package alert

// 다시 시도하는 실행의 알림이다. 계약은 docs/design/v0.2.md의 「다시 시도하는 실행」에 있다.

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var errNoRun = errors.New("alert: 실행 id가 비어 있음")

// Claim은 ids를 실행 runID가 내보낸 것으로 남기고, 이 실행이 낼 id만 돌려준다.
// 다른 실행이 같은 심각도나 page로 먼저 남긴 것은 뺀다. 없는 발생의 id가 있으면 아무것도 남기지 않는다.
func (s *Store) Claim(ctx context.Context, runID string, ids []string, now time.Time) ([]string, error) {
	if runID == "" {
		return nil, errNoRun
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("alert: 트랜잭션 시작: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var mine []string
	for _, id := range ids {
		fingerprint, number, severity, err := parseNoticeID(id)
		if err != nil {
			return nil, err
		}
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM notice
			WHERE fingerprint = ? AND number = ? AND severity IN (?, 'page') AND run_id IS NOT ?)`,
			fingerprint, number, severity, runID).Scan(&taken); err != nil {
			return nil, fmt.Errorf("alert: 알림 읽기: %w", err)
		}
		if taken {
			continue
		}
		if err := markNotified(ctx, tx, id, runID, now.Unix()); err != nil {
			return nil, err
		}
		mine = append(mine, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("alert: 커밋: %w", err)
	}
	return mine, nil
}

// Claimed는 실행 runID가 앞선 시도에서 Claim으로 남긴 알림이다. 순서는 Due와 같다.
// 다시 시도한 실행은 Observe와 Due 대신 이것을 다시 낸다. 비어 있으면 처음부터 한다.
func (s *Store) Claimed(ctx context.Context, runID string) ([]Notice, error) {
	if runID == "" {
		return nil, errNoRun
	}
	return s.notices(ctx, `SELECT `+occurrenceColumns+`, n.severity, n.kind
		FROM notice n JOIN occurrence o ON o.fingerprint = n.fingerprint AND o.number = n.number
		WHERE n.run_id = ? ORDER BY o.fingerprint, o.number, n.severity`, runID)
}
