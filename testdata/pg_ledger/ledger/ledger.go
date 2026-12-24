// Package ledger is the application layer of a double-entry ledger. It declares the store it
// needs; package postgres implements it with ledger's own types, so ledger cannot import it.
package ledger

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

type Side string

const (
	Debit  Side = "debit"
	Credit Side = "credit"
)

type Line struct {
	AccountID uuid.UUID
	Side      Side
	Amount    int64
}

type Journal struct {
	Memo  string
	Lines []Line
}

type Store interface {
	OpenAccount(ctx context.Context, owner, currency string) (uuid.UUID, error)
	PostJournal(ctx context.Context, j Journal) (uuid.UUID, error)
	RenameArchived(ctx context.Context, id uuid.UUID, owner string) error
}

// Notifier is implemented outside this module.
type Notifier interface {
	JournalPosted(ctx context.Context, id uuid.UUID) (*Receipt, error)
}

type Receipt struct{ Provider string }

type Service struct {
	store  Store
	notify Notifier
}

func NewService(store Store, notify Notifier) *Service {
	return &Service{store: store, notify: notify}
}

func (s *Service) Open(ctx context.Context, owner, currency string) (uuid.UUID, error) {
	return s.store.OpenAccount(ctx, owner, currency)
}

// Post forgets three rules: the two sides may be the same account, the memo may be blank, and a
// user account may go below zero.
func (s *Service) Post(ctx context.Context, j Journal) (uuid.UUID, error) {
	if j.Memo == "" {
		return uuid.Nil, errors.New("memo is required")
	}
	if len(j.Lines) < 2 {
		return uuid.Nil, errors.New("a journal needs at least two lines")
	}
	for _, l := range j.Lines {
		if l.Amount <= 0 {
			return uuid.Nil, errors.New("amount must be positive")
		}
	}
	id, err := s.store.PostJournal(ctx, j)
	if err != nil {
		return uuid.Nil, err
	}
	r, err := s.notify.JournalPosted(ctx, id)
	if err != nil {
		return uuid.Nil, err
	}
	_ = r.Provider
	return id, nil
}

// RenameArchived never matches a row: no account is ever archived.
func (s *Service) RenameArchived(ctx context.Context, id uuid.UUID, owner string) error {
	return s.store.RenameArchived(ctx, id, owner)
}
