package ratelimit

import (
	"context"
	"testing"
)

func BenchmarkWaitNUnlimitedParallel(b *testing.B) {
	lim := New(0)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := lim.WaitN(ctx, 16384); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
