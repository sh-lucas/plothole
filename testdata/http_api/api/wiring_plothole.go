//go:build plothole

package api

import (
	"database/sql"
	"net/http"
)

func PlotholeNewServer(conn *sql.DB) *Server {
	return NewServer(conn, "trusted-client", "top-secret")
}

func PlotholeRequest(r *http.Request, _ *sql.DB) *http.Request {
	r.SetBasicAuth("trusted-client", "top-secret")
	return r
}
