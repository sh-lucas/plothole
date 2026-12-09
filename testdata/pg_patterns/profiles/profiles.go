// Package profiles models cn-raven's Postgres contact/profile patterns with emit_interface: true,
// regex CHECK constraints, OCC versioning, pre.* transition invariants, Postgres clock, and Postgres idempotency.
package profiles

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"pgpatterns/internal/db"
)

type Service struct {
	pool *pgxpool.Pool
	q    db.Querier
	Now  func() time.Time
}

func NewService(pool *pgxpool.Pool, q db.Querier, now func() time.Time) *Service {
	if q == nil && pool != nil {
		q = db.New(pool)
	}
	return &Service{pool: pool, q: q, Now: now}
}

var (
	ErrInvalid = errors.New("invalid input")
	ErrVersion = errors.New("contact version mismatch")
)

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) tx(ctx context.Context, fn func(q db.Querier) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(db.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func validEmail(e string) bool {
	at := strings.IndexByte(e, '@')
	dot := strings.LastIndexByte(e, '.')
	return at > 0 && dot > at+1 && dot < len(e)-1
}

// VerifyEmail marks the user's current email as verified using the controlled clock.
func (s *Service) VerifyEmail(ctx context.Context, userID uuid.UUID) error {
	return s.tx(ctx, func(q db.Querier) error {
		u, err := q.GetUserForUpdate(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Active || u.EmailVerifiedAt != nil {
			return nil
		}
		return q.VerifyEmail(ctx, s.now(), userID, u.ContactVersion)
	})
}

// UpdateContactSafe uses FOR UPDATE, is idempotent on replay, clears email_verified_at on change,
// and appends a contact_audit record atomically with incrementing contact_version.
func (s *Service) UpdateContactSafe(ctx context.Context, userID uuid.UUID, email string) error {
	if !validEmail(email) {
		return ErrInvalid
	}
	return s.tx(ctx, func(q db.Querier) error {
		u, err := q.GetUserForUpdate(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Active {
			return ErrInvalid
		}
		if u.Email == email {
			return nil
		}
		if err := q.ApplyContactSafe(ctx, email, userID); err != nil {
			return err
		}
		return q.InsertContactAudit(ctx, userID, u.Email, email)
	})
}

// UpdateContactKeepVerified: BUG (transition invariant) — changes email without clearing email_verified_at.
func (s *Service) UpdateContactKeepVerified(ctx context.Context, userID uuid.UUID, email string) error {
	if !validEmail(email) {
		return ErrInvalid
	}
	return s.tx(ctx, func(q db.Querier) error {
		u, err := q.GetUserForUpdate(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Active || u.Email == email {
			return nil
		}
		if err := q.ApplyContactKeepVerified(ctx, email, userID); err != nil {
			return err
		}
		return q.InsertContactAudit(ctx, userID, u.Email, email)
	})
}

// UpdateContactNonIdempotent: BUG (Postgres idempotency) — increments contact_version and inserts
// a duplicate audit row even when replayed with the exact same email.
func (s *Service) UpdateContactNonIdempotent(ctx context.Context, userID uuid.UUID, email string) error {
	if !validEmail(email) {
		return ErrInvalid
	}
	return s.tx(ctx, func(q db.Querier) error {
		u, err := q.GetUserForUpdate(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Active {
			return ErrInvalid
		}
		if err := q.ApplyContactSafe(ctx, email, userID); err != nil {
			return err
		}
		return q.InsertContactAudit(ctx, userID, u.Email, email)
	})
}

// UpdateContactRacy: BUG (Postgres intra-tx OCC race) — reads user without FOR UPDATE and writes
// absolute contact_version = cur + 1 without checking WHERE contact_version = cur.
// Sequentially contact_version == COUNT(contact_audit), but concurrently two calls both write version=1
// while inserting two contact_audit rows.
func (s *Service) UpdateContactRacy(ctx context.Context, userID uuid.UUID, email string) error {
	if !validEmail(email) {
		return ErrInvalid
	}
	return s.tx(ctx, func(q db.Querier) error {
		u, err := q.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Active || u.Email == email {
			return nil
		}
		if err := q.InsertContactAudit(ctx, userID, u.Email, email); err != nil {
			return err
		}
		return q.ApplyContactSetVersion(ctx, email, u.ContactVersion+1, userID)
	})
}

// LinkProfile creates a service profile expiring 12 hours from s.now().
func (s *Service) LinkProfile(ctx context.Context, userID uuid.UUID, clientID string) error {
	return s.q.InsertProfile(ctx, userID, clientID, "sub-"+clientID, s.now().Add(12*time.Hour))
}

// RevokeProfile is idempotent: revoking an already-revoked profile is a no-op.
func (s *Service) RevokeProfile(ctx context.Context, userID uuid.UUID, clientID string) error {
	return s.q.RevokeProfile(ctx, s.now(), userID, clientID)
}

// ExpireProfile: BUG (Postgres clock-dependent transition violation) — once the controlled clock
// passes expires_at, revokes the profile AND mistakenly deletes contact_audit rows (violating append-only audit).
func (s *Service) ExpireProfile(ctx context.Context, userID uuid.UUID, clientID string) error {
	return s.tx(ctx, func(q db.Querier) error {
		p, err := q.GetProfile(ctx, userID, clientID)
		if err != nil {
			return err
		}
		if !s.now().After(p.ExpiresAt) {
			return nil
		}
		if err := q.RevokeProfile(ctx, s.now(), userID, clientID); err != nil {
			return err
		}
		return q.DeleteContactAuditForUser(ctx, userID)
	})
}
