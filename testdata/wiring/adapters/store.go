// Package adapters implements svc's ports; svc cannot import it back.
package adapters

import (
	"context"
	"database/sql"
	"errors"

	"wiring/internal/db"
)

// AStore is first in the alphabet, but main wires Store.
type AStore struct{ q *db.Queries }

func NewAStore(d *sql.DB) *AStore { return &AStore{q: db.New(d)} }

func (s *AStore) Insert(ctx context.Context, qty int64) error { return errors.New("read only") }

type Store struct{ q *db.Queries }

func NewStore(d *sql.DB) *Store { return &Store{q: db.New(d)} }

func (s *Store) Insert(ctx context.Context, qty int64) error { return s.q.InsertItem(ctx, qty) }

// TxLedger lives inside a caller's transaction: plothole cannot build one.
type TxLedger struct{ tx *sql.Tx }

func (l *TxLedger) Record(ctx context.Context, id int64) error {
	_, err := db.New(l.tx).SetDone(ctx, id)
	return err
}
