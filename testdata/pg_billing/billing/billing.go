// Package billing is a deep-search fixture on Postgres: subscriptions billed per period with a
// controlled clock. Periods last one clock step (24h), so the planted sequence bugs need the
// search to interleave business calls with clock advances:
//
//   - Resume of a subscription canceled while past due (its open invoice voided) brings it back
//     'active' with nothing paid for the period: Subscribe → +24h → Bill → Cancel → Resume
//     (active_paid_is_covered).
//   - Resume after the period ended marks the subscription 'past_due' without issuing a new
//     invoice: Subscribe → +24h → Bill → Cancel → +24h → Resume (past_due_has_open_invoice).
//   - StartTrial counts the customer's subscriptions without locking the customer row, unlike
//     Subscribe, so concurrent sign-ups both pass the check (RACE under READ COMMITTED).
package billing

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgbilling/internal/db"
)

const period = 24 * time.Hour

var ErrState = errors.New("invalid state")

type Service struct {
	pool *pgxpool.Pool
	Now  func() time.Time
}

func NewService(pool *pgxpool.Pool, now func() time.Time) *Service {
	return &Service{pool: pool, Now: now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) tx(ctx context.Context, fn func(q *db.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(db.New(tx)) })
}

func (s *Service) CreateCustomer(ctx context.Context) (int64, error) {
	return db.New(s.pool).CreateCustomer(ctx)
}

// StartTrial gives a customer without subscriptions one free period.
// BUG (race): unlike Subscribe it does not lock the customer before counting.
func (s *Service) StartTrial(ctx context.Context, customerID int64) (int64, error) {
	var id int64
	err := s.tx(ctx, func(q *db.Queries) error {
		live, err := q.CountLiveSubscriptions(ctx, customerID)
		if err != nil {
			return err
		}
		trials, err := q.CountTrials(ctx, customerID)
		if err != nil {
			return err
		}
		if live > 0 || trials > 0 {
			return ErrState
		}
		id, err = q.CreateSubscription(ctx, db.CreateSubscriptionParams{
			CustomerID: customerID, Kind: "trial", Status: "trialing", PeriodEnd: s.now().Add(period),
		})
		return err
	})
	return id, err
}

// Subscribe starts a paid subscription and charges the first period up front.
func (s *Service) Subscribe(ctx context.Context, customerID int64) (int64, error) {
	var id int64
	err := s.tx(ctx, func(q *db.Queries) error {
		if _, err := q.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		live, err := q.CountLiveSubscriptions(ctx, customerID)
		if err != nil {
			return err
		}
		if live > 0 {
			return ErrState
		}
		end := s.now().Add(period)
		id, err = q.CreateSubscription(ctx, db.CreateSubscriptionParams{
			CustomerID: customerID, Kind: "paid", Status: "active", PeriodEnd: end,
		})
		if err != nil {
			return err
		}
		_, err = q.CreateInvoice(ctx, db.CreateInvoiceParams{SubscriptionID: id, Status: "paid", PeriodEnd: end})
		return err
	})
	return id, err
}

// Bill closes a finished period: it issues an open invoice for the next one and marks the
// subscription past due until the invoice is paid.
func (s *Service) Bill(ctx context.Context, subscriptionID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		sub, err := q.GetSubscriptionForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.Status != "trialing" && sub.Status != "active" {
			return ErrState
		}
		if sub.PeriodEnd.After(s.now()) {
			return ErrState // period still running
		}
		next := sub.PeriodEnd.Add(period)
		if _, err := q.CreateInvoice(ctx, db.CreateInvoiceParams{SubscriptionID: sub.ID, Status: "open", PeriodEnd: next}); err != nil {
			return err
		}
		return q.AdvancePeriod(ctx, db.AdvancePeriodParams{ID: sub.ID, Status: "past_due", PeriodEnd: next})
	})
}

func (s *Service) Pay(ctx context.Context, invoiceID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		inv, err := q.GetInvoiceForUpdate(ctx, invoiceID)
		if err != nil {
			return err
		}
		if inv.Status != "open" {
			return ErrState
		}
		sub, err := q.GetSubscriptionForUpdate(ctx, inv.SubscriptionID)
		if err != nil {
			return err
		}
		if err := q.SetInvoiceStatus(ctx, db.SetInvoiceStatusParams{ID: inv.ID, Status: "paid"}); err != nil {
			return err
		}
		if sub.Status == "past_due" && sub.PeriodEnd.Equal(inv.PeriodEnd) {
			return q.SetSubscriptionStatus(ctx, db.SetSubscriptionStatusParams{ID: sub.ID, Status: "active"})
		}
		return nil
	})
}

// Cancel stops a subscription and voids whatever is still unpaid.
func (s *Service) Cancel(ctx context.Context, subscriptionID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		sub, err := q.GetSubscriptionForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.Status == "canceled" {
			return ErrState
		}
		if err := q.VoidOpenInvoices(ctx, sub.ID); err != nil {
			return err
		}
		return q.SetSubscriptionStatus(ctx, db.SetSubscriptionStatusParams{ID: sub.ID, Status: "canceled"})
	})
}

// Resume undoes a cancellation if the customer has no other live subscription.
// BUG: it infers the status from the clock and the trial flag only; the invoice voided by
// Cancel is neither paid nor reissued.
func (s *Service) Resume(ctx context.Context, subscriptionID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		sub, err := q.GetSubscriptionForUpdate(ctx, subscriptionID)
		if err != nil {
			return err
		}
		if sub.Status != "canceled" {
			return ErrState
		}
		if _, err := q.LockCustomer(ctx, sub.CustomerID); err != nil {
			return err
		}
		live, err := q.CountLiveSubscriptions(ctx, sub.CustomerID)
		if err != nil {
			return err
		}
		if live > 0 {
			return ErrState
		}
		status := "active"
		switch {
		case !sub.PeriodEnd.After(s.now()):
			status = "past_due"
		case sub.Kind == "trial":
			paid, err := q.HasPaidInvoiceFor(ctx, db.HasPaidInvoiceForParams{SubscriptionID: sub.ID, PeriodEnd: sub.PeriodEnd})
			if err != nil {
				return err
			}
			if !paid {
				status = "trialing"
			}
		}
		return q.SetSubscriptionStatus(ctx, db.SetSubscriptionStatusParams{ID: sub.ID, Status: status})
	})
}
