//go:build !windows && (!linux || (!amd64 && !arm64))

package contentscan

import (
	"context"
	"io"
)

func runContainer(context.Context, string, string, int64, io.Reader) ([]byte, error) {
	return nil, ErrBlocked
}
