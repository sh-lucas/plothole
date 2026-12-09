// Package conc exercises deep Postgres concurrency patterns:
// 1. Write skew (READ COMMITTED vs SERIALIZABLE)
// 2. Job queue claiming (SELECT without lock vs WITH ... FOR UPDATE SKIP LOCKED)
// 3. Multi-entity wallet transfer (self-transfer bug vs ordered FOR UPDATE locking)
package conc

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgconc/internal/db"
)

type Service struct {
	pool *pgxpool.Pool
}

func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

var ErrRejected = errors.New("rejected")

func (s *Service) tx(ctx context.Context, opts pgx.TxOptions, fn func(q *db.Queries) error) error {
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- Domain 1: On-call doctors (write skew) ----

func (s *Service) AddDoctor(ctx context.Context, name string) (int64, error) {
	return db.New(s.pool).AddDoctor(ctx, name)
}

// LeaveOnCallUnsafe: BUG (write skew) — checks COUNT(on_call) >= 2 under READ COMMITTED,
// then updates only its own doctor row. Safe sequentially, broken when two doctors leave concurrently.
func (s *Service) LeaveOnCallUnsafe(ctx context.Context, id int64) error {
	return s.tx(ctx, pgx.TxOptions{}, func(q *db.Queries) error {
		n, err := q.CountOnCallDoctors(ctx)
		if err != nil {
			return err
		}
		if n < 2 {
			return ErrRejected
		}
		return q.SetDoctorOffCall(ctx, id)
	})
}

// LeaveOnCallSerializable uses SERIALIZABLE isolation so Postgres aborts one of the concurrent
// write-skew transactions with SQLSTATE 40001.
func (s *Service) LeaveOnCallSerializable(ctx context.Context, id int64) error {
	return s.tx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(q *db.Queries) error {
		n, err := q.CountOnCallDoctors(ctx)
		if err != nil {
			return err
		}
		if n < 2 {
			return ErrRejected
		}
		return q.SetDoctorOffCall(ctx, id)
	})
}

// ---- Domain 2: Job queue (FOR UPDATE SKIP LOCKED) ----

func (s *Service) EnqueueJob(ctx context.Context) (int64, error) {
	return db.New(s.pool).EnqueueJob(ctx)
}

// ClaimUnsafe: BUG (concurrent double-claim) — selects queued job without row lock,
// inserts job_run, and marks job running. Two concurrent workers claim the same job.
func (s *Service) ClaimUnsafe(ctx context.Context) error {
	return s.tx(ctx, pgx.TxOptions{}, func(q *db.Queries) error {
		id, err := q.PickQueuedJobUnsafe(ctx)
		if err != nil {
			return err
		}
		if err := q.InsertJobRun(ctx, id); err != nil {
			return err
		}
		return q.MarkJobRunning(ctx, id)
	})
}

// ClaimSkipLocked uses CTE + FOR UPDATE SKIP LOCKED so concurrent workers never claim the same job.
func (s *Service) ClaimSkipLocked(ctx context.Context) error {
	return s.tx(ctx, pgx.TxOptions{}, func(q *db.Queries) error {
		id, err := q.ClaimJobSkipLocked(ctx)
		if err != nil {
			return err
		}
		return q.InsertJobRun(ctx, id)
	})
}

// ---- Domain 3: Multi-entity transfer ----

func (s *Service) CreateWallet(ctx context.Context) (int64, error) {
	return db.New(s.pool).CreateWallet(ctx)
}

// TransferSelfBug: BUG (self-transfer creates money) — reads both wallets into local vars
// without checking fromID == toID; when fromID == toID, the credit overwrites the debit.
func (s *Service) TransferSelfBug(ctx context.Context, fromID, toID int64, amount int32) error {
	if amount <= 0 {
		return ErrRejected
	}
	return s.tx(ctx, pgx.TxOptions{}, func(q *db.Queries) error {
		from, err := q.GetWalletForUpdate(ctx, fromID)
		if err != nil {
			return err
		}
		to, err := q.GetWalletForUpdate(ctx, toID)
		if err != nil {
			return err
		}
		if from.Balance < amount {
			return ErrRejected
		}
		if err := q.SetWalletBalance(ctx, from.Balance-amount, fromID); err != nil {
			return err
		}
		return q.SetWalletBalance(ctx, to.Balance+amount, toID)
	})
}

// TransferSafe rejects self-transfer and acquires FOR UPDATE locks in ascending ID order.
func (s *Service) TransferSafe(ctx context.Context, fromID, toID int64, amount int32) error {
	if amount <= 0 || fromID == toID {
		return ErrRejected
	}
	return s.tx(ctx, pgx.TxOptions{}, func(q *db.Queries) error {
		first, second := fromID, toID
		if first > second {
			first, second = second, first
		}
		w1, err := q.GetWalletForUpdate(ctx, first)
		if err != nil {
			return err
		}
		w2, err := q.GetWalletForUpdate(ctx, second)
		if err != nil {
			return err
		}
		from, to := w1, w2
		if fromID != first {
			from, to = w2, w1
		}
		if from.Balance < amount {
			return ErrRejected
		}
		if err := q.SetWalletBalance(ctx, from.Balance-amount, fromID); err != nil {
			return err
		}
		return q.SetWalletBalance(ctx, to.Balance+amount, toID)
	})
}
