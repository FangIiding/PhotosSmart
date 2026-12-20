package core

import (
	"context"
	"io"
	"sync/atomic"
)

type budgetKey struct{}
type budget struct {
	bytes atomic.Int64
	stop  context.CancelFunc
}

func WithUploadBudget(parent context.Context, limit int64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	b := &budget{stop: cancel}
	b.bytes.Store(limit)
	return context.WithValue(ctx, budgetKey{}, b), cancel
}

type budgetReader struct {
	io.Reader
	b *budget
}

func (r *budgetReader) Read(p []byte) (int, error) {
	for {
		left := r.b.bytes.Load()
		if left <= 0 {
			r.b.stop()
			return 0, context.Canceled
		}
		n := min(int64(len(p)), left)
		if r.b.bytes.CompareAndSwap(left, left-n) {
			return r.Reader.Read(p[:n])
		}
	}
}

type fixedKey struct{}

func PinBenchRoute(ctx context.Context, index int) context.Context {
	return context.WithValue(ctx, fixedKey{}, index)
}
