// Package jobs is the domain core of a dispatch service: staff offer a job to workers one at a
// time, a worker accepts, starts and finishes it, staff pay it.
//
// The planted bug needs correlated arguments: Accept tolerates a job that is already 'assigned'
// (meant to make a retried accept harmless) and does not withdraw the other pending offers. When a
// job was offered twice, the second worker can accept too. Reaching it takes Offer → Offer →
// Accept → Accept, and the second Accept must name the second offer, its job and its worker
// together: {OfferID: offer.id, JobID: offer.job_id, WorkerID: offer.worker_id} of the last offer.
package jobs

import (
	"context"
	"database/sql"
	"errors"

	"dispatch/auth"
	"dispatch/internal/db"
)

var ErrState = errors.New("invalid state")

type Service struct{ db *sql.DB }

func NewService(conn *sql.DB) *Service { return &Service{db: conn} }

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

// Response names one offer the way the worker app sends it.
type Response struct {
	OfferID  int64
	JobID    int64
	WorkerID int64
}

// Actor is who performed a step, recorded in job_event.
type Actor struct {
	Kind auth.Kind
	ID   int64
}

// Offer offers an open or already offered job to the next worker.
func (s *Service) Offer(ctx context.Context, jobID int64) (int64, error) {
	var id int64
	err := s.tx(ctx, func(q *db.Queries) error {
		j, err := q.GetJob(ctx, jobID)
		if err != nil {
			return err
		}
		if j.Status != "open" && j.Status != "offered" {
			return ErrState
		}
		w, err := q.NextWorker(ctx, jobID)
		if err != nil {
			return err
		}
		if id, err = q.CreateOffer(ctx, db.CreateOfferParams{JobID: jobID, WorkerID: w}); err != nil {
			return err
		}
		return q.SetJobStatus(ctx, db.SetJobStatusParams{Status: "offered", ID: jobID})
	})
	return id, err
}

func (s *Service) offer(ctx context.Context, q *db.Queries, in Response, status string) (db.Job, error) {
	o, err := q.GetOffer(ctx, db.GetOfferParams{ID: in.OfferID, JobID: in.JobID, WorkerID: in.WorkerID})
	if err != nil {
		return db.Job{}, err
	}
	if o.Status != status {
		return db.Job{}, ErrState
	}
	return q.GetJob(ctx, in.JobID)
}

// Accept accepts a pending offer. BUG: an 'assigned' job is tolerated and the job's other
// pending offers stay pending.
func (s *Service) Accept(ctx context.Context, in Response) error {
	return s.tx(ctx, func(q *db.Queries) error {
		j, err := s.offer(ctx, q, in, "pending")
		if err != nil {
			return err
		}
		if j.Status != "offered" && j.Status != "assigned" {
			return ErrState
		}
		if err := q.SetOfferStatus(ctx, db.SetOfferStatusParams{Status: "accepted", ID: in.OfferID}); err != nil {
			return err
		}
		return q.SetJobStatus(ctx, db.SetJobStatusParams{Status: "assigned", ID: in.JobID})
	})
}

// Decline declines a pending offer.
func (s *Service) Decline(ctx context.Context, in Response) error {
	return s.tx(ctx, func(q *db.Queries) error {
		if _, err := s.offer(ctx, q, in, "pending"); err != nil {
			return err
		}
		if err := q.SetOfferStatus(ctx, db.SetOfferStatusParams{Status: "declined", ID: in.OfferID}); err != nil {
			return err
		}
		return q.ReopenOfferedJobs(ctx)
	})
}

// ExpireOffers expires every pending offer and reopens jobs left without one.
func (s *Service) ExpireOffers(ctx context.Context) (int64, error) {
	var n int64
	err := s.tx(ctx, func(q *db.Queries) error {
		var err error
		if n, err = q.ExpirePendingOffers(ctx); err != nil {
			return err
		}
		return q.ReopenOfferedJobs(ctx)
	})
	return n, err
}

func (s *Service) advance(ctx context.Context, in Response, from, to string) error {
	return s.tx(ctx, func(q *db.Queries) error {
		j, err := s.offer(ctx, q, in, "accepted")
		if err != nil {
			return err
		}
		if j.Status != from {
			return ErrState
		}
		return q.SetJobStatus(ctx, db.SetJobStatusParams{Status: to, ID: in.JobID})
	})
}

// Start starts an assigned job; only the worker whose offer was accepted can.
func (s *Service) Start(ctx context.Context, in Response) error {
	return s.advance(ctx, in, "assigned", "started")
}

// Finish finishes a started job.
func (s *Service) Finish(ctx context.Context, in Response) error {
	return s.advance(ctx, in, "started", "done")
}

// Pay pays a done job on behalf of by, who the caller has authorized.
func (s *Service) Pay(ctx context.Context, jobID int64, by Actor) error {
	return s.tx(ctx, func(q *db.Queries) error {
		j, err := q.GetJob(ctx, jobID)
		if err != nil {
			return err
		}
		if j.Status != "done" {
			return ErrState
		}
		if err := q.SetJobStatus(ctx, db.SetJobStatusParams{Status: "paid", ID: jobID}); err != nil {
			return err
		}
		return q.LogEvent(ctx, db.LogEventParams{JobID: jobID, Status: "paid", ActorKind: string(by.Kind), ActorID: by.ID})
	})
}
