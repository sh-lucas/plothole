// Package bank is the archsem self-test target: three planted state bugs.
package bank

import (
	"context"
	"database/sql"
	"errors"

	"toy/internal/db"
)

type Service struct{ db *sql.DB }

func NewService(d *sql.DB) *Service { return &Service{db: d} }

var ErrState = errors.New("invalid state")

func (s *Service) tx(ctx context.Context, f func(q *db.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(db.New(s.db).WithTx(tx)); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) Open(ctx context.Context) (int64, error) {
	return db.New(s.db).InsertAccount(ctx)
}

func (s *Service) Deposit(ctx context.Context, id, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != "open" {
			return ErrState
		}
		if err := q.InsertEntry(ctx, id, amount); err != nil {
			return err
		}
		return q.AddBalance(ctx, amount, id)
	})
}

// Withdraw: BUG (race) — the balance is read outside the transaction and written back as an
// absolute value, so two concurrent withdrawals lose one update.
func (s *Service) Withdraw(ctx context.Context, id, amount int64) error {
	a, err := db.New(s.db).GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Status != "open" || amount <= 0 || a.Balance < amount {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		if err := q.InsertEntry(ctx, id, -amount); err != nil {
			return err
		}
		return q.SetBalance(ctx, a.Balance-amount, id)
	})
}

func (s *Service) PlaceHold(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != "open" {
			return ErrState
		}
		return q.InsertHold(ctx, id)
	})
}

func (s *Service) Freeze(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != "open" {
			return ErrState
		}
		return q.SetStatus(ctx, "frozen", id)
	})
}

// Close: BUG (sequence) — only the open path releases the holds; PlaceHold → Freeze → Close
// leaves a closed account with an active hold.
func (s *Service) Close(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		switch a.Status {
		case "open":
			if err := q.ReleaseHolds(ctx, id); err != nil {
				return err
			}
		case "frozen":
		default:
			return ErrState
		}
		return q.SetStatus(ctx, "closed", id)
	})
}

// Refund: BUG (sequential, one step) — credits the ledger but not the balance.
func (s *Service) Refund(ctx context.Context, id, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		return q.InsertEntry(ctx, id, amount)
	})
}

// Reopen: BUG (transition) — "closed" is meant to be final; no state invariant can see it.
func (s *Service) Reopen(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != "closed" {
			return ErrState
		}
		return q.SetStatus(ctx, "open", id)
	})
}
