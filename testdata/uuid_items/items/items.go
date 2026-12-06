// Package items is a Phase 2 self-test target exercising UUID PKs, composite PKs,
// seeds.column_values, state.numeric_buckets, and //go:build plothole wiring hooks.
package items

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"uuid_items/internal/db"
)

type actorKey struct{}

// WithActor binds an authenticated actor to ctx.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

var (
	ErrUnconfigured = errors.New("service unconfigured")
	ErrNoActor      = errors.New("missing actor")
	ErrState        = errors.New("invalid state")
)

type Service struct {
	db     *sql.DB
	apiKey string
}

// NewService requires a non-empty apiKey; PlotholeNewService supplies one under -tags plothole.
func NewService(d *sql.DB, apiKey string) *Service {
	return &Service{db: d, apiKey: apiKey}
}

func (s *Service) guard(ctx context.Context) error {
	if s.apiKey == "" {
		return ErrUnconfigured
	}
	if actor, _ := ctx.Value(actorKey{}).(string); actor == "" {
		return ErrNoActor
	}
	return nil
}

func (s *Service) tx(ctx context.Context, f func(q *db.Queries) error) error {
	if err := s.guard(ctx); err != nil {
		return err
	}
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

func (s *Service) Create(ctx context.Context) (uuid.UUID, error) {
	id := uuid.New()
	err := s.tx(ctx, func(q *db.Queries) error {
		return q.InsertItem(ctx, id)
	})
	return id, err
}

func (s *Service) AddStock(ctx context.Context, itemID uuid.UUID, delta int64) error {
	if delta <= 0 {
		return ErrState
	}
	return s.tx(ctx, func(q *db.Queries) error {
		it, err := q.GetItem(ctx, itemID)
		if err != nil {
			return err
		}
		if it.Status != "draft" {
			return ErrState
		}
		return q.AddItemStock(ctx, delta, itemID)
	})
}

func (s *Service) AttachTag(ctx context.Context, itemID uuid.UUID, tagID string) error {
	return s.tx(ctx, func(q *db.Queries) error {
		it, err := q.GetItem(ctx, itemID)
		if err != nil {
			return err
		}
		if it.Status != "draft" {
			return ErrState
		}
		return q.AttachItemTag(ctx, itemID, tagID)
	})
}

func (s *Service) Publish(ctx context.Context, itemID uuid.UUID) error {
	return s.tx(ctx, func(q *db.Queries) error {
		it, err := q.GetItem(ctx, itemID)
		if err != nil {
			return err
		}
		if it.Status != "draft" || it.Stock <= 0 {
			return ErrState
		}
		return q.SetItemStatus(ctx, "published", itemID)
	})
}

// Archive: BUG (sequence) — archiving a draft item deactivates its tags,
// but archiving a published item forgets to deactivate them.
func (s *Service) Archive(ctx context.Context, itemID uuid.UUID) error {
	return s.tx(ctx, func(q *db.Queries) error {
		it, err := q.GetItem(ctx, itemID)
		if err != nil {
			return err
		}
		switch it.Status {
		case "draft":
			if err := q.DeactivateItemTags(ctx, itemID); err != nil {
				return err
			}
		case "published":
			// BUG: forgets to deactivate active item_tag rows
		default:
			return ErrState
		}
		return q.SetItemStatus(ctx, "archived", itemID)
	})
}
