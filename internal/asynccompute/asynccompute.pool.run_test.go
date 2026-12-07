package asynccompute_test

import (
	"context"
	"testing"

	"github.com/james-lawrence/torrent/internal/asynccompute"
	"github.com/stretchr/testify/require"
)

func TestPoolRun(t *testing.T) {
	t.Run("rejects an already canceled context even when the queue has room", func(t *testing.T) {
		pool := asynccompute.New(func(ctx context.Context, w int) error { return nil }, asynccompute.Backlog[int](64))
		defer pool.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		for i := range 500 {
			require.Error(t, pool.Run(ctx, i))
		}
	})
}
