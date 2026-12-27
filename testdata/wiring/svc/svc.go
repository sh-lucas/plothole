// Package svc has one receiver per way a dependency can be hard to build.
package svc

import (
	"context"
	"database/sql"
	"io"
	"time"

	"wiring/internal/db"
	mail "wiring/mail/v1"
	sms "wiring/sms/v1"
)

type Store interface {
	Insert(ctx context.Context, qty int64) error
}

// Ported gets its store from a package that imports this one.
type Ported struct{ store Store }

func NewPorted(s Store) *Ported { return &Ported{store: s} }

func (s *Ported) Add(ctx context.Context) error { return s.store.Insert(ctx, 13) }

// Notifier needs two interfaces with the same package and type name, and random bytes.
type Notifier struct {
	q    *db.Queries
	mail mail.Client
	sms  sms.Client
	rand io.Reader
}

func NewNotifier(d *sql.DB, m mail.Client, s sms.Client, r io.Reader) *Notifier {
	return &Notifier{q: db.New(d), mail: m, sms: s, rand: r}
}

func (n *Notifier) Add(ctx context.Context) error {
	var token [8]byte
	if _, err := io.ReadFull(n.rand, token[:]); err != nil {
		return err
	}
	if err := n.mail.SendMail(ctx, "x"); err != nil {
		return err
	}
	if err := n.sms.SendSMS(ctx, "x"); err != nil {
		return err
	}
	return n.q.InsertItem(ctx, 13)
}

// Sticky keeps the first error it saw.
type Sticky struct {
	Q   *db.Queries
	err error
}

func (s *Sticky) Add(ctx context.Context) error {
	if s.err != nil {
		return s.err
	}
	return s.Q.InsertItem(ctx, 13)
}

// Limits has no implementation in the module.
type Limits interface {
	Max(ctx context.Context) (int64, error)
}

type Limited struct {
	q      *db.Queries
	limits Limits
}

func NewLimited(d *sql.DB, l Limits) *Limited { return &Limited{q: db.New(d), limits: l} }

func (s *Limited) Add(ctx context.Context, qty int64) error {
	limit, err := s.limits.Max(ctx)
	if err != nil {
		return err
	}
	return s.q.InsertItem(ctx, min(qty, limit))
}

// Left and Right hold each other and are joined after construction.
type (
	Lefter interface {
		Left(ctx context.Context) error
	}
	Righter interface {
		Right(ctx context.Context) error
	}
	Left struct {
		q *db.Queries
		r Righter
	}
	Right struct {
		q *db.Queries
		l Lefter
	}
)

func (l *Left) Left(ctx context.Context) error   { return l.q.InsertItem(ctx, 13) }
func (r *Right) Right(ctx context.Context) error { return r.q.InsertItem(ctx, 13) }

func Join(d *sql.DB) (*Left, *Right) {
	l, r := &Left{q: db.New(d)}, &Right{q: db.New(d)}
	l.r, r.l = r, l
	return l, r
}

// Scheduler names time.Time only through a stub, and cannot be built because of its transaction.
type Scheduler interface {
	At(ctx context.Context, at time.Time) error
}

type Batch struct {
	s  Scheduler
	tx *sql.Tx
}

func NewBatch(s Scheduler, tx *sql.Tx) *Batch { return &Batch{s: s, tx: tx} }

func (b *Batch) Finish(ctx context.Context, id int64) error {
	_, err := db.New(b.tx).SetDone(ctx, id)
	return err
}

// Ledger is implemented with the database, by a type plothole cannot build.
type Ledger interface {
	Record(ctx context.Context, id int64) error
}

type Closer struct {
	q      *db.Queries
	ledger Ledger
}

func NewCloser(d *sql.DB, l Ledger) *Closer { return &Closer{q: db.New(d), ledger: l} }

func (c *Closer) Close(ctx context.Context, id int64) error {
	if _, err := c.q.SetDone(ctx, id); err != nil {
		return err
	}
	return c.ledger.Record(ctx, id)
}

func (c *Closer) Clamp(ctx context.Context) error { return c.q.InsertItem(ctx, -1) }

type Clamp struct{ q *db.Queries }

func NewClamp(d *sql.DB) *Clamp { return &Clamp{q: db.New(d)} }

func (c *Clamp) Add(ctx context.Context) error { return c.q.InsertItem(ctx, -1) }
