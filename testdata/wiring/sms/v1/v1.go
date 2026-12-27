package v1

import "context"

type Client interface {
	SendSMS(ctx context.Context, to string) error
}
