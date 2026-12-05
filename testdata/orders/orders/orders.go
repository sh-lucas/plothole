// Package orders is the README example target: a multi-step state bug where
// refunding a paid order leaves the order in 'paid' so Ship still ships it.
package orders

import (
	"context"
	"database/sql"
	"errors"

	"orders/internal/db"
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

func (s *Service) Create(ctx context.Context) (int64, error) {
	return db.New(s.db).InsertOrder(ctx)
}

func (s *Service) Pay(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOrder(ctx, id)
		if err != nil {
			return err
		}
		if o.Status != "pending" {
			return ErrState
		}
		if err := q.InsertPayment(ctx, id); err != nil {
			return err
		}
		return q.SetOrderStatus(ctx, "paid", id)
	})
}

// Refund: BUG (sequence) — marks the payment as refunded but forgets to cancel
// or revert the order status, so Pay → Refund → Ship ships an unpaid order.
func (s *Service) Refund(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOrder(ctx, id)
		if err != nil {
			return err
		}
		if o.Status != "paid" {
			return ErrState
		}
		return q.RefundPayments(ctx, id)
	})
}

func (s *Service) Cancel(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOrder(ctx, id)
		if err != nil {
			return err
		}
		if o.Status != "pending" {
			return ErrState
		}
		return q.SetOrderStatus(ctx, "cancelled", id)
	})
}

func (s *Service) Ship(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOrder(ctx, id)
		if err != nil {
			return err
		}
		if o.Status != "paid" {
			return ErrState
		}
		return q.SetOrderStatus(ctx, "shipped", id)
	})
}
