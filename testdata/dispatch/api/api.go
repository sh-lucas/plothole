// Package api is the HTTP-facing layer: each handler takes the decoded request and the caller
// from the context (put there by an authentication middleware), checks who may do what, and calls
// the domain with the caller as the worker or actor.
//
// The planted bug needs the caller to vary: Pay checks that the job is done but not that the
// caller is staff, so a worker can pay their own job. Offer is staff-only and Accept/Start/Finish
// are worker-only, so a single fixed caller cannot even reach a done job through this layer.
package api

import (
	"context"

	"dispatch/auth"
	"dispatch/jobs"
)

type Handler struct{ svc *jobs.Service }

func NewHandler(svc *jobs.Service) *Handler { return &Handler{svc: svc} }

type JobInput struct{ JobID int64 }

type OfferInput struct {
	OfferID int64
	JobID   int64
}

func caller(ctx context.Context, want auth.Kind) (auth.Principal, error) {
	p, ok := auth.From(ctx)
	if !ok || p.Kind != want {
		return auth.Principal{}, auth.ErrForbidden
	}
	return p, nil
}

func (h *Handler) Offer(ctx context.Context, in JobInput) error {
	if _, err := caller(ctx, auth.Staff); err != nil {
		return err
	}
	_, err := h.svc.Offer(ctx, in.JobID)
	return err
}

func (h *Handler) worker(ctx context.Context, in OfferInput, fn func(context.Context, jobs.Response) error) error {
	p, err := caller(ctx, auth.Worker)
	if err != nil {
		return err
	}
	return fn(ctx, jobs.Response{OfferID: in.OfferID, JobID: in.JobID, WorkerID: p.ID})
}

func (h *Handler) Accept(ctx context.Context, in OfferInput) error {
	return h.worker(ctx, in, h.svc.Accept)
}

func (h *Handler) Start(ctx context.Context, in OfferInput) error {
	return h.worker(ctx, in, h.svc.Start)
}

func (h *Handler) Finish(ctx context.Context, in OfferInput) error {
	return h.worker(ctx, in, h.svc.Finish)
}

// Pay BUG: any authenticated caller may pay.
func (h *Handler) Pay(ctx context.Context, in JobInput) error {
	p, ok := auth.From(ctx)
	if !ok {
		return auth.ErrForbidden
	}
	return h.svc.Pay(ctx, in.JobID, jobs.Actor{Kind: p.Kind, ID: p.ID})
}
