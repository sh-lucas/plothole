package shop

import (
	"context"
	"crypto/rand"
	"errors"

	"faults/internal/db"
)

func (s *Shop) issue(ctx context.Context) error {
	code := rand.Text() // another one in every run
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := q.CreateTicket(ctx, code); err != nil {
			return err
		}
		return q.CreateLine(ctx, code)
	})
}

// Issue tries the whole transaction once more, which is right: nothing to report.
func (s *Shop) Issue(ctx context.Context) error {
	if err := s.issue(ctx); err != nil {
		return s.issue(ctx)
	}
	return nil
}

// Send marks the ticket when it could not be sent. The caller hears an error and the database
// changed, but on purpose.
func (s *Shop) Send(ctx context.Context, code string) error {
	q := db.New(s.d)
	if st, err := q.GetTicket(ctx, code); err != nil {
		return err
	} else if st != "new" {
		return errors.New("not new")
	}
	err := q.SetTicket(ctx, db.SetTicketParams{Status: "sent", Code: code})
	if err != nil {
		q.SetTicket(ctx, db.SetTicketParams{Status: "failed", Code: code})
	}
	return err
}
