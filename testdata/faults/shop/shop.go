// Package shop has one method per way of handling a statement that fails.
package shop

import (
	"context"
	"database/sql"
	"strings"

	"faults/internal/db"
)

type Shop struct{ d *sql.DB }

// New turns on WAL mode, as most services with SQLite do.
func New(d *sql.DB) *Shop {
	d.Exec("PRAGMA journal_mode=WAL;" + strings.Repeat(" -- as in a long setup script\n", 200))
	return &Shop{d: d}
}

func (s *Shop) inTx(ctx context.Context, fn func(q *db.Queries) error) error {
	tx, err := s.d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(db.New(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Shop) Open(ctx context.Context) error { return db.New(s.d).CreateAccount(ctx) }

// Good returns every error, and undoes everything.
func (s *Shop) Good(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if _, err := q.GetBalance(ctx, id); err != nil {
			return err
		}
		if err := q.AddBalance(ctx, db.AddBalanceParams{Balance: 1, ID: id}); err != nil {
			return err
		}
		return q.InsertEntry(ctx, db.InsertEntryParams{AccountID: id, Amount: 1})
	})
}

// Forgets drops the error of the entry: the balance moves without one.
func (s *Shop) Forgets(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if _, err := q.GetBalance(ctx, id); err != nil {
			return err
		}
		if err := q.AddBalance(ctx, db.AddBalanceParams{Balance: 1, ID: id}); err != nil {
			return err
		}
		_ = q.InsertEntry(ctx, db.InsertEntryParams{AccountID: id, Amount: 1})
		return nil
	})
}

// Late writes the receipt after the commit: when that fails the caller hears an error about a
// payment that was made.
func (s *Shop) Late(ctx context.Context, id int64) error {
	if err := s.Good(ctx, id); err != nil {
		return err
	}
	return db.New(s.d).InsertReceipt(ctx, id)
}

// Quiet does the same and says nothing.
func (s *Shop) Quiet(ctx context.Context, id int64) error {
	if err := s.Good(ctx, id); err != nil {
		return err
	}
	_ = db.New(s.d).InsertReceipt(ctx, id)
	return nil
}

// Twice saves the payment and then fails to read it back: the retry pays again.
func (s *Shop) Twice(ctx context.Context, id int64) (int64, error) {
	if err := s.Good(ctx, id); err != nil {
		return 0, err
	}
	return db.New(s.d).GetBalance(ctx, id)
}

// Void does the same, but voiding twice is voiding once.
func (s *Shop) Void(ctx context.Context, id int64) (int64, error) {
	if err := db.New(s.d).DropReceipts(ctx, id); err != nil {
		return 0, err
	}
	return db.New(s.d).GetBalance(ctx, id)
}

// Touch leaves the balance as it was. What it changes is where no invariant looks, and it hides
// that the receipt is missing.
func (s *Shop) Touch(ctx context.Context, id int64) error {
	q := db.New(s.d)
	if err := q.AddBalance(ctx, db.AddBalanceParams{Balance: 0, ID: id}); err != nil {
		return err
	}
	_ = q.InsertReceipt(ctx, id)
	return nil
}
