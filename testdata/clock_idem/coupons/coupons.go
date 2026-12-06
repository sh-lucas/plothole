// Package coupons is a test fixture exercising plothole's controlled clock
// (injected func() time.Time auto-wired to zzplothole.Now(ctx)) and opt-in
// idempotency checking.
package coupons

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"clock_idem/internal/db"
)

type Service struct {
	db  *sql.DB
	Now func() time.Time
}

var (
	ErrExpired  = errors.New("coupon expired")
	ErrRedeemed = errors.New("coupon already redeemed")
)

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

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

func parseTime(raw string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02 15:04:05", raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

func (s *Service) Create(ctx context.Context) (int64, error) {
	exp := s.now().Add(12 * time.Hour).Format("2006-01-02 15:04:05")
	return db.New(s.db).InsertCoupon(ctx, exp)
}

// Redeem: BUG (non-idempotent) — increments uses and marks 'redeemed',
// but forgets to return early when the coupon is already 'redeemed'.
func (s *Service) Redeem(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		c, err := q.GetCoupon(ctx, id)
		if err != nil {
			return err
		}
		if c.Status == "expired" {
			return ErrExpired
		}
		return q.MarkRedeemed(ctx, id)
	})
}

// Cancel is idempotent: cancelling an already-expired coupon is a no-op.
func (s *Service) Cancel(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		c, err := q.GetCoupon(ctx, id)
		if err != nil {
			return err
		}
		if c.Status == "expired" {
			return nil
		}
		if c.Status == "redeemed" {
			return ErrRedeemed
		}
		return q.SetCouponStatus(ctx, "expired", id)
	})
}

// ExpireIfPast: BUG (clock-dependent transition violation) — only runs once
// Now() passes expires_at, and mistakenly expires even already-'redeemed' coupons.
func (s *Service) ExpireIfPast(ctx context.Context, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		c, err := q.GetCoupon(ctx, id)
		if err != nil {
			return err
		}
		exp, err := parseTime(c.ExpiresAt)
		if err != nil {
			return err
		}
		if !s.now().After(exp) {
			return nil
		}
		if c.Status == "expired" {
			return nil
		}
		return q.SetCouponStatus(ctx, "expired", id)
	})
}
