// Package api models a real Go 1.22+ net/http server (like cn-raven):
// ServeMux route patterns, unexported HandlerFunc methods, r.PathValue,
// local decode() helper with anonymous request structs, and inline BasicAuth.
package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"httpapi/internal/db"
)

type Server struct {
	db     *sql.DB
	q      *db.Queries
	client string
	secret string
}

func NewServer(conn *sql.DB, client, secret string) *Server {
	return &Server{db: conn, q: db.New(conn), client: client, secret: secret}
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	m.HandleFunc("POST /v1/profiles", s.createProfile)
	m.HandleFunc("PUT /v1/profiles/{local_subject}/contacts", s.updateContacts)
	m.HandleFunc("POST /v1/profiles/{local_subject}/verify", s.verifyEmail)
	m.HandleFunc("DELETE /v1/profiles/{local_subject}", s.revokeProfile)
	m.HandleFunc("POST /v1/profiles/{local_subject}/touch", s.touchProfile)
	return m
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return errors.New("expected application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func (s *Server) auth(w http.ResponseWriter, r *http.Request) bool {
	u, p, ok := r.BasicAuth()
	if !ok || u != s.client || p != s.secret {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return false
	}
	return true
}

func validEmail(e string) bool {
	at := strings.IndexByte(e, '@')
	dot := strings.LastIndexByte(e, '.')
	return at > 0 && dot > at+1 && dot < len(e)-1
}

func (s *Server) createProfile(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var in struct {
		LocalSubject string `json:"local_subject"`
		Email        string `json:"email"`
	}
	if decode(w, r, &in) != nil || in.LocalSubject == "" || !validEmail(in.Email) {
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
		return
	}
	if _, err := s.q.CreateProfile(r.Context(), in.LocalSubject, in.Email); err != nil {
		http.Error(w, `{"error":"conflict"}`, http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// updateContacts: BUG — changes email without resetting email_verified = 0.
func (s *Server) updateContacts(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	sub := r.PathValue("local_subject")
	if sub == "" {
		http.Error(w, `{"error":"missing_subject"}`, http.StatusBadRequest)
		return
	}
	var in struct {
		Email *string `json:"email"`
	}
	if decode(w, r, &in) != nil || in.Email == nil || !validEmail(*in.Email) {
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
		return
	}
	cur, err := s.q.GetProfileBySubject(r.Context(), sub)
	if err != nil || cur.Revoked == 1 {
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		return
	}
	if cur.Email == *in.Email {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := s.q.UpdateProfileEmailKeepVerified(r.Context(), *in.Email, sub); err != nil {
		http.Error(w, `{"error":"db_error"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) verifyEmail(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	sub := r.PathValue("local_subject")
	if sub == "" {
		http.Error(w, `{"error":"missing_subject"}`, http.StatusBadRequest)
		return
	}
	cur, err := s.q.GetProfileBySubject(r.Context(), sub)
	if err != nil || cur.Revoked == 1 {
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		return
	}
	if err := s.q.VerifyProfileEmail(r.Context(), sub); err != nil {
		http.Error(w, `{"error":"db_error"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// revokeProfile is idempotent: revoking an already-revoked profile is a no-op (204).
func (s *Server) revokeProfile(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	sub := r.PathValue("local_subject")
	if sub == "" {
		http.Error(w, `{"error":"missing_subject"}`, http.StatusBadRequest)
		return
	}
	if err := s.q.RevokeProfile(r.Context(), sub); err != nil {
		http.Error(w, `{"error":"db_error"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// touchProfile: BUG (non-idempotent) — bumps contact_version on every repeat call.
func (s *Server) touchProfile(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	sub := r.PathValue("local_subject")
	if sub == "" {
		http.Error(w, `{"error":"missing_subject"}`, http.StatusBadRequest)
		return
	}
	cur, err := s.q.GetProfileBySubject(r.Context(), sub)
	if err != nil || cur.Revoked == 1 {
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		return
	}
	if err := s.q.BumpVersion(r.Context(), sub); err != nil {
		http.Error(w, `{"error":"db_error"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}
