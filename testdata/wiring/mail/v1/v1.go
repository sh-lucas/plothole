package v1

import "context"

type Client interface {
	SendMail(ctx context.Context, to string) error
}
