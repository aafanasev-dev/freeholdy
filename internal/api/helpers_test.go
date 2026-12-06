package api

import "context"

func contextWithBearer(tok string) context.Context {
	return context.WithValue(context.Background(), bearerKey, tok)
}
