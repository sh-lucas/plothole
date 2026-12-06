// Package bank is the plothole Postgres self-test target (pgx/v5 + intra-tx races).
package bank

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgbank/internal/db"
)

type Service struct {
	pool *pgxpool.Pool
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

var ErrState = errors.New("invalid state")

func (s *Service) tx(ctx context.Context, f func(q *db.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := f(db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) Open(ctx context.Context) (uuid.UUID, error) {
	return db.New(s.pool).InsertAccount(ctx)
}

func (s *Service) Deposit(ctx context.Context, id uuid.UUID, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen {
			return ErrState
		}
		if err := q.InsertEntry(ctx, id, amount); err != nil {
			return err
		}
		return q.AddBalance(ctx, amount, id)
	})
}

func (s *Service) Freeze(ctx context.Context, id uuid.UUID) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen {
			return ErrState
		}
		return q.SetStatus(ctx, db.AccountStatusFrozen, id)
	})
}

func (s *Service) Close(ctx context.Context, id uuid.UUID) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen && a.Status != db.AccountStatusFrozen {
			return ErrState
		}
		return q.SetStatus(ctx, db.AccountStatusClosed, id)
	})
}

// Refund: BUG (sequential, reachable) — updates account balance without creating a ledger entry.
func (s *Service) Refund(ctx context.Context, id uuid.UUID, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen {
			return ErrState
		}
		return q.AddBalance(ctx, amount, id)
	})
}

// Reopen: BUG (transition) — violates closed_is_final (checked via pre.account).
func (s *Service) Reopen(ctx context.Context, id uuid.UUID) error {
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusClosed {
			return ErrState
		}
		return q.SetStatus(ctx, db.AccountStatusOpen, id)
	})
}

// WithdrawUnsafe: BUG (intra-tx race) — opens BEGIN...COMMIT, reads balance WITHOUT FOR UPDATE,
// validates balance >= amount, then writes entry and sets absolute balance.
// Correct sequentially, but loses an update under concurrent intra-tx interleaving.
func (s *Service) WithdrawUnsafe(ctx context.Context, id uuid.UUID, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen || a.Balance < amount {
			return ErrState
		}
		if err := q.InsertEntry(ctx, id, -amount); err != nil {
			return err
		}
		return q.SetBalance(ctx, a.Balance-amount, id)
	})
}

// WithdrawSafe: uses SELECT ... FOR UPDATE inside the transaction, serializing concurrent
// withdrawals and exercising pg_blocking_pids lock detection without producing any race.
func (s *Service) WithdrawSafe(ctx context.Context, id uuid.UUID, amount int64) error {
	if amount <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		a, err := q.GetAccountForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if a.Status != db.AccountStatusOpen || a.Balance < amount {
			return ErrState
		}
		if err := q.InsertEntry(ctx, id, -amount); err != nil {
			return err
		}
		return q.SetBalance(ctx, a.Balance-amount, id)
	})
}
