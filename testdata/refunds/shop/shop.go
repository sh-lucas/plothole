// Package shop has handlers whose inputs a router validates before calling them (see Route), the
// way frameworks built on go-playground/validator do.
package shop

import (
	"context"
	"database/sql"
	"errors"

	"github.com/go-playground/validator/v10"

	"refunds/internal/db"
)

type Shop struct{ q *db.Queries }

func New(conn *sql.DB) *Shop { return &Shop{q: db.New(conn)} }

// Route is what production calls: the tags are checked before the handler runs.
func Route[In any](h func(context.Context, In) error) func(context.Context, In) error {
	v := validator.New(validator.WithRequiredStructEnabled())
	return func(ctx context.Context, in In) error {
		if err := v.Struct(in); err != nil {
			return err
		}
		return h(ctx, in)
	}
}

type BuyInput struct {
	Cents int64 `validate:"min=100"`
}

func (s *Shop) Buy(ctx context.Context, in BuyInput) error {
	return s.q.InsertPurchase(ctx, in.Cents)
}

type PayInput struct {
	PurchaseID int64 `validate:"required"`
}

func (s *Shop) Pay(ctx context.Context, in PayInput) error {
	n, err := s.q.MarkPaid(ctx, in.PurchaseID)
	if err == nil && n == 0 {
		return errors.New("purchase is not open")
	}
	return err
}

type RefundInput struct {
	PurchaseID int64  `validate:"required"`
	Cents      int64  `validate:"min=1"`
	Reason     string `validate:"required,oneof=damaged late other"`
}

// Refund compares with the wrong operator: a refund of one cent more than the price passes.
func (s *Shop) Refund(ctx context.Context, in RefundInput) error {
	p, err := s.q.GetPurchase(ctx, in.PurchaseID)
	if err != nil {
		return err
	}
	if p.Status != "paid" {
		return errors.New("purchase is not paid")
	}
	if in.Cents > p.Cents+1 {
		return errors.New("refund exceeds the price")
	}
	return s.q.InsertRefund(ctx, db.InsertRefundParams{PurchaseID: p.ID, Cents: in.Cents, Reason: in.Reason})
}
