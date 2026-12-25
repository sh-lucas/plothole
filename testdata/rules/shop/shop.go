// Package shop has one method per kind of rule that plothole guards must tell apart, and a few
// branches that are not rules.
package shop

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"rules/internal/db"
)

type Shop struct{ d *sql.DB }

func New(d *sql.DB) *Shop { return &Shop{d: d} }

var ErrState = errors.New("wrong state")

func (s *Shop) Create(ctx context.Context) error { return db.New(s.d).CreateJob(ctx) }

// Flag breaks flag_never_set.
func (s *Shop) Flag(ctx context.Context, id int64) error { return db.New(s.d).SetFlag(ctx, id) }

func (s *Shop) move(ctx context.Context, id int64, allowed func(status string) bool, to string) error {
	q := db.New(s.d)
	st, err := q.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if !allowed(st) {
		return ErrState
	}
	return q.SetStatus(ctx, db.SetStatusParams{Status: to, ID: id})
}

// Finish has a rule nobody watches: a paid job would go back to done.
func (s *Shop) Finish(ctx context.Context, id int64) error {
	q := db.New(s.d)
	st, err := q.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if st != "open" {
		return ErrState
	}
	return q.SetStatus(ctx, db.SetStatusParams{Status: "done", ID: id})
}

// Again refuses to write what is already there: without the rule nothing changes.
func (s *Shop) Again(ctx context.Context, id int64) error {
	q := db.New(s.d)
	st, err := q.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if st == "done" {
		return ErrState
	}
	return q.SetStatus(ctx, db.SetStatusParams{Status: "done", ID: id})
}

// Pick has branches in a function that only computes a value.
func (s *Shop) Pick(ctx context.Context, id int64) error {
	i := slices.IndexFunc([]string{"open", "done"}, func(v string) bool {
		if v == "done" {
			return true
		}
		return false
	})
	return s.move(ctx, id, func(string) bool { return i >= 0 }, "done")
}

// Named has a parameter that hides a predeclared type from the code around the rule.
func (s *Shop) Named(ctx context.Context, bool string) error {
	if bool == "" {
		return ErrState
	}
	return s.Create(ctx)
}

// Pay has its rule in the query, inside a CASE.
func (s *Shop) Pay(ctx context.Context, id int64) error {
	n, err := db.New(s.d).Pay(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrState
	}
	return nil
}

// Reopen has its rule in a query with a list of parameters.
func (s *Shop) Reopen(ctx context.Context, id int64) error {
	return db.New(s.d).Reopen(ctx, []int64{id})
}

func (s *Shop) Join(ctx context.Context, orgID, userID int64) error {
	return db.New(s.d).AddMember(ctx, db.AddMemberParams{OrgID: orgID, UserID: userID})
}

// Leave names a row by both halves of its key.
func (s *Shop) Leave(ctx context.Context, orgID, userID int64) error {
	return db.New(s.d).DropMember(ctx, db.DropMemberParams{OrgID: orgID, UserID: userID})
}
