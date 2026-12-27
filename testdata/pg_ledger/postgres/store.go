// Package postgres implements ledger.Store.
package postgres

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgledger/internal/db"
	"pgledger/ledger"
)

type store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) ledger.Store { return &store{pool: pool} }

func (s *store) OpenAccount(ctx context.Context, owner, currency string) (uuid.UUID, error) {
	return db.New(s.pool).InsertAccount(ctx, db.InsertAccountParams{Owner: owner, Kind: "user", Currency: currency})
}

func (s *store) PostJournal(ctx context.Context, j ledger.Journal) (id uuid.UUID, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(s.pool).WithTx(tx)
		if id, err = q.InsertJournal(ctx, j.Memo); err != nil {
			return err
		}
		for _, l := range j.Lines {
			if err := q.InsertPosting(ctx, db.InsertPostingParams{JournalID: id, AccountID: l.AccountID, Side: db.Side(l.Side), Amount: l.Amount}); err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

func (s *store) RenameArchived(ctx context.Context, id uuid.UUID, owner string) error {
	return db.New(s.pool).RenameArchived(ctx, db.RenameArchivedParams{Owner: owner, ID: id})
}
