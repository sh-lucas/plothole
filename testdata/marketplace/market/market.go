// Package market is a deep-search fixture: a listing marketplace with offers and escrow.
//
// Every entrypoint checks its own preconditions, and no single step is wrong in isolation.
// The planted bugs only surface after long, specific sequences across three tables:
//
//   - ResolveForBuyer refunds the escrow but leaves the offer 'accepted'; once the listing is
//     active again a second offer can be accepted (8 steps to one_accepted_offer_per_listing).
//   - Withdraw also accepts a 'reserved' listing and leaves its funded escrow 'held'; delivery
//     can still be confirmed afterwards (7 steps to released_escrow_requires_sold), and after a
//     relist and a second sale the stale escrow pays out again (12 steps to no_double_payout).
//   - AcceptOffer reads the listing outside its transaction, so two concurrent accepts on the
//     same listing both succeed (RACE on one_accepted_offer_per_listing).
package market

import (
	"context"
	"database/sql"
	"errors"

	"marketplace/internal/db"
)

type Service struct{ db *sql.DB }

func NewService(conn *sql.DB) *Service { return &Service{db: conn} }

var ErrState = errors.New("invalid state")

func (s *Service) tx(ctx context.Context, fn func(q *db.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(db.New(s.db).WithTx(tx)); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) CreateListing(ctx context.Context) (int64, error) {
	return db.New(s.db).CreateListing(ctx)
}

func (s *Service) Publish(ctx context.Context, listingID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		l, err := q.GetListing(ctx, listingID)
		if err != nil {
			return err
		}
		if l.Status != "draft" {
			return ErrState
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "active", ID: listingID})
	})
}

// Withdraw takes a listing off the market and rejects its pending offers.
// BUG: it also accepts a 'reserved' listing, leaving the accepted offer and its escrow behind.
func (s *Service) Withdraw(ctx context.Context, listingID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		l, err := q.GetListing(ctx, listingID)
		if err != nil {
			return err
		}
		if l.Status != "active" && l.Status != "reserved" {
			return ErrState
		}
		if err := q.RejectPendingOffers(ctx, listingID); err != nil {
			return err
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "withdrawn", ID: listingID})
	})
}

// Relist puts a withdrawn listing back on the market. Offers accepted before the withdrawal
// are closed so they cannot be funded anymore.
func (s *Service) Relist(ctx context.Context, listingID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		l, err := q.GetListing(ctx, listingID)
		if err != nil {
			return err
		}
		if l.Status != "withdrawn" {
			return ErrState
		}
		if err := q.CloseAcceptedOffers(ctx, listingID); err != nil {
			return err
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "active", ID: listingID})
	})
}

func (s *Service) MakeOffer(ctx context.Context, listingID int64) (int64, error) {
	var id int64
	err := s.tx(ctx, func(q *db.Queries) error {
		l, err := q.GetListing(ctx, listingID)
		if err != nil {
			return err
		}
		if l.Status != "active" {
			return ErrState
		}
		id, err = q.CreateOffer(ctx, listingID)
		return err
	})
	return id, err
}

func (s *Service) CancelOffer(ctx context.Context, offerID int64) error {
	return s.setPendingOffer(ctx, offerID, "withdrawn")
}

func (s *Service) RejectOffer(ctx context.Context, offerID int64) error {
	return s.setPendingOffer(ctx, offerID, "rejected")
}

func (s *Service) setPendingOffer(ctx context.Context, offerID int64, to string) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOffer(ctx, offerID)
		if err != nil {
			return err
		}
		if o.Status != "pending" {
			return ErrState
		}
		return q.SetOfferStatus(ctx, db.SetOfferStatusParams{Status: to, ID: offerID})
	})
}

// AcceptOffer reserves the listing for one pending offer.
// BUG (race): the listing status is read before the transaction starts.
func (s *Service) AcceptOffer(ctx context.Context, offerID int64) error {
	o, err := db.New(s.db).GetOffer(ctx, offerID)
	if err != nil {
		return err
	}
	l, err := db.New(s.db).GetListing(ctx, o.ListingID)
	if err != nil {
		return err
	}
	if l.Status != "active" {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOffer(ctx, offerID)
		if err != nil {
			return err
		}
		if o.Status != "pending" {
			return ErrState
		}
		if err := q.SetOfferStatus(ctx, db.SetOfferStatusParams{Status: "accepted", ID: offerID}); err != nil {
			return err
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "reserved", ID: o.ListingID})
	})
}

// BackOut lets the buyer leave an accepted offer before paying; the listing goes back on sale.
func (s *Service) BackOut(ctx context.Context, offerID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOffer(ctx, offerID)
		if err != nil {
			return err
		}
		if o.Status != "accepted" {
			return ErrState
		}
		if _, err := q.GetEscrowByOffer(ctx, offerID); err == nil {
			return ErrState // already paid: must go through a dispute
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		l, err := q.GetListing(ctx, o.ListingID)
		if err != nil {
			return err
		}
		if l.Status != "reserved" {
			return ErrState
		}
		if err := q.SetOfferStatus(ctx, db.SetOfferStatusParams{Status: "withdrawn", ID: offerID}); err != nil {
			return err
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "active", ID: o.ListingID})
	})
}

// Fund pays an accepted offer into escrow.
func (s *Service) Fund(ctx context.Context, offerID int64) (int64, error) {
	var id int64
	err := s.tx(ctx, func(q *db.Queries) error {
		o, err := q.GetOffer(ctx, offerID)
		if err != nil {
			return err
		}
		if o.Status != "accepted" {
			return ErrState
		}
		l, err := q.GetListing(ctx, o.ListingID)
		if err != nil {
			return err
		}
		if l.Status != "reserved" {
			return ErrState
		}
		id, err = q.CreateEscrow(ctx, offerID)
		return err
	})
	return id, err
}

// ConfirmDelivery releases a held escrow to the seller and closes the sale.
func (s *Service) ConfirmDelivery(ctx context.Context, escrowID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		e, err := q.GetEscrow(ctx, escrowID)
		if err != nil {
			return err
		}
		if e.Status != "held" {
			return ErrState
		}
		o, err := q.GetOffer(ctx, e.OfferID)
		if err != nil {
			return err
		}
		if err := q.SetEscrowStatus(ctx, db.SetEscrowStatusParams{Status: "released", ID: escrowID}); err != nil {
			return err
		}
		return q.MarkListingSold(ctx, o.ListingID)
	})
}

func (s *Service) OpenDispute(ctx context.Context, escrowID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		e, err := q.GetEscrow(ctx, escrowID)
		if err != nil {
			return err
		}
		if e.Status != "held" {
			return ErrState
		}
		return q.SetEscrowStatus(ctx, db.SetEscrowStatusParams{Status: "disputed", ID: escrowID})
	})
}

// ResolveForBuyer refunds a disputed escrow and puts the listing back on sale.
// BUG: the offer stays 'accepted'.
func (s *Service) ResolveForBuyer(ctx context.Context, escrowID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		e, err := q.GetEscrow(ctx, escrowID)
		if err != nil {
			return err
		}
		if e.Status != "disputed" {
			return ErrState
		}
		o, err := q.GetOffer(ctx, e.OfferID)
		if err != nil {
			return err
		}
		if err := q.SetEscrowStatus(ctx, db.SetEscrowStatusParams{Status: "refunded", ID: escrowID}); err != nil {
			return err
		}
		return q.SetListingStatus(ctx, db.SetListingStatusParams{Status: "active", ID: o.ListingID})
	})
}

func (s *Service) ResolveForSeller(ctx context.Context, escrowID int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		e, err := q.GetEscrow(ctx, escrowID)
		if err != nil {
			return err
		}
		if e.Status != "disputed" {
			return ErrState
		}
		o, err := q.GetOffer(ctx, e.OfferID)
		if err != nil {
			return err
		}
		if err := q.SetEscrowStatus(ctx, db.SetEscrowStatusParams{Status: "released", ID: escrowID}); err != nil {
			return err
		}
		return q.MarkListingSold(ctx, o.ListingID)
	})
}
