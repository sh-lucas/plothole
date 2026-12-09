// Package flow models agyx-next patterns: STRICT SQLite tables, multi-step workflow,
// package-level cron function ExpireAssignments(ctx, db, now), AFTER DELETE trigger + CASCADE,
// editado_em timestamp on idempotent check, and an unrelated catalog table.
package flow

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"workflowscale/internal/db"
)

type Service struct {
	db  *sql.DB
	Now func() time.Time
}

func NewService(conn *sql.DB, now func() time.Time) *Service {
	return &Service{db: conn, Now: now}
}

var ErrTransition = errors.New("invalid transition")

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) stamp() string {
	return s.now().Format("2006-01-02 15:04:05")
}

func (s *Service) tx(ctx context.Context, fn func(q *db.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(db.New(s.db).WithTx(tx)); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) Queue(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status != "draft" {
			return ErrTransition
		}
		return q.SetTicketStatus(ctx, "queued", s.stamp(), id)
	})
}

func (s *Service) Assign(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status != "queued" {
			return ErrTransition
		}
		exp := s.now().Add(12 * time.Hour).Format("2006-01-02 15:04:05")
		if _, err := q.InsertAssignment(ctx, id, exp); err != nil {
			return err
		}
		return q.SetTicketStatus(ctx, "assigned", s.stamp(), id)
	})
}

func (s *Service) Complete(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status != "assigned" {
			return ErrTransition
		}
		as, err := q.ListAssignments(ctx, id)
		if err != nil || len(as) == 0 {
			return ErrTransition
		}
		for _, a := range as {
			if a.Status == "active" {
				if err := q.SetAssignmentStatus(ctx, "completed", a.ID); err != nil {
					return err
				}
			}
		}
		return q.SetTicketStatus(ctx, "done", s.stamp(), id)
	})
}

func (s *Service) Pay(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status != "done" {
			return ErrTransition
		}
		return q.SetTicketStatus(ctx, "paid", s.stamp(), id)
	})
}

// MarkChecked is idempotent even though it refreshes editado_em using wall-clock timestamp.
func (s *Service) MarkChecked(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status == "cancelled" {
			return ErrTransition
		}
		// Refresh editado_em with wall-clock nanoseconds to test editado_em exclusion in idempotency.
		return q.SetTicketChecked(ctx, time.Now().UTC().Format(time.RFC3339Nano), id)
	})
}

// DeleteDraft deletes a draft ticket, firing the AFTER DELETE trigger and ON DELETE CASCADE.
func (s *Service) DeleteDraft(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		tk, err := q.GetTicket(ctx, id)
		if err != nil {
			return err
		}
		if tk.Status != "draft" {
			return ErrTransition
		}
		return q.DeleteTicket(ctx, id)
	})
}

// ExpireAssignments is a package-level cron function (like agyx-next's seguros.Expire).
// BUG: expires ALL assignments whose expires_at < now, even 'completed' ones for 'paid' tickets!
func ExpireAssignments(ctx context.Context, conn *sql.DB, now time.Time) (int, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	q := db.New(conn).WithTx(tx)
	cutoff := now.UTC().Format("2006-01-02 15:04:05")
	rows, err := q.ListExpiredAssignments(ctx, cutoff)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	for _, a := range rows {
		if a.Status == "expired" {
			continue
		}
		if err := q.SetAssignmentStatus(ctx, "expired", a.ID); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(rows), nil
}

// CatalogService touches only unrelated_catalog (disjoint from ticket/assignment).
type CatalogService struct {
	db *sql.DB
}

func NewCatalogService(conn *sql.DB) *CatalogService { return &CatalogService{db: conn} }

func (c *CatalogService) SetStage(ctx context.Context, id int64, etapa string) error {
	return db.New(c.db).UpdateCatalog(ctx, etapa, id)
}
