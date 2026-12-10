package flow

import (
	"context"
	"database/sql"
	"time"

	"workflowscale/internal/db"
)

// RunExpiryWorker is a background worker loop: it only returns
// when ctx is cancelled. A call that runs into plothole's per-call deadline must be reported
// as a timeout, never as a completed run.
func RunExpiryWorker(ctx context.Context, conn *sql.DB) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Hour):
			if _, err := ExpireAssignments(ctx, conn, time.Now()); err != nil {
				return err
			}
		}
	}
}

// ClaimHangsOnRetry returns at once on the first call (draft, unchecked -> checked), but a retry
// writes an audit row and then blocks until ctx is cancelled. The idempotency check must count
// that retry as a timeout, not judge its partial writes as NON-IDEMPOTENT.
func ClaimHangsOnRetry(ctx context.Context, conn *sql.DB, id int64) error {
	q := db.New(conn)
	tk, err := q.GetTicket(ctx, id)
	if err != nil {
		return err
	}
	if tk.Checked == 1 {
		if err := q.InsertAudit(ctx, id, "retry"); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}
	if tk.Status != "draft" {
		return ErrTransition
	}
	return q.SetTicketChecked(ctx, "2026-01-01 00:00:00", id)
}
