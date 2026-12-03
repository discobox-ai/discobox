package cli

import "github.com/discobox-ai/discobox/cli/internal/sandboxcreate"

func expectResponse[T any](res any) (*T, error) {
	if out, ok := res.(*T); ok {
		return out, nil
	}
	return nil, sandboxcreate.ResponseError(res)
}

func expectNoContent[T any](res any) error {
	_, err := expectResponse[T](res)
	return err
}
