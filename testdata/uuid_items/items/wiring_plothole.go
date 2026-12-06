//go:build plothole

package items

import (
	"context"
	"database/sql"
)

func PlotholeNewService(db *sql.DB) *Service {
	return NewService(db, "plothole-test-key")
}

func PlotholeContext(ctx context.Context) context.Context {
	return WithActor(ctx, "plothole-tester")
}
