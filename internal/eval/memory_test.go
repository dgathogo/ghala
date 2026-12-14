package eval_test

import (
	"errors"
	"sync"
	"testing"

	"ghala.dev/internal/eval"
)

func TestMemoryAccount_BasicsAndHierarchy(t *testing.T) {
	if eval.DefaultWorkMemBytes != 64<<20 {
		t.Fatalf("DefaultWorkMemBytes = %d, want %d", eval.DefaultWorkMemBytes, 64<<20)
	}
	if eval.DefaultBatchSize != 1024 {
		t.Fatalf("DefaultBatchSize = %d, want 1024", eval.DefaultBatchSize)
	}

	root := eval.NewMemoryAccount(1024, nil)
	if root.Limit() != 1024 {
		t.Fatalf("Limit = %d, want 1024", root.Limit())
	}

	childA := eval.NewMemoryAccount(600, root)
	childB := eval.NewMemoryAccount(600, root)

	if err := childA.Reserve(500); err != nil {
		t.Fatalf("childA.Reserve(500) err: %v", err)
	}
	if childA.Used() != 500 || root.Used() != 500 {
		t.Fatalf("used mismatch: childA=%d root=%d", childA.Used(), root.Used())
	}

	// Parent overflow must roll back without leaking child or parent bytes.
	if err := childB.Reserve(550); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("childB.Reserve(550) = %v, want ErrMemoryLimitExceeded", err)
	}
	if childB.Used() != 0 || root.Used() != 500 {
		t.Fatalf("rollback leak: childB=%d root=%d", childB.Used(), root.Used())
	}

	// Child overflow must also leave parent untouched.
	if err := childA.Reserve(200); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("childA.Reserve(200) = %v, want ErrMemoryLimitExceeded", err)
	}
	if childA.Used() != 500 || root.Used() != 500 {
		t.Fatalf("child overflow leak: childA=%d root=%d", childA.Used(), root.Used())
	}

	if err := childA.Reallocate(500, 600); err != nil {
		t.Fatalf("Reallocate(500, 600) err: %v", err)
	}
	if err := childA.Reallocate(600, 700); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("Reallocate(600, 700) = %v, want ErrMemoryLimitExceeded", err)
	}
	if childA.Used() != 600 || childA.Peak() != 600 || root.Used() != 600 || root.Peak() != 600 {
		t.Fatalf(
			"unexpected state: childA=(%d,%d) root=(%d,%d)",
			childA.Used(),
			childA.Peak(),
			root.Used(),
			root.Peak(),
		)
	}

	childA.Release(600)
	if childA.Used() != 0 || root.Used() != 0 {
		t.Fatalf("release leak: childA=%d root=%d", childA.Used(), root.Used())
	}

	// Default and unlimited constructors.
	def := eval.NewMemoryAccount(0, nil)
	if def.Limit() != eval.DefaultWorkMemBytes {
		t.Fatalf("default Limit() = %d, want %d", def.Limit(), eval.DefaultWorkMemBytes)
	}
	unlim := eval.NewUnlimitedMemoryAccount(root)
	if unlim.Limit() != 0 {
		t.Fatalf("unlimited Limit() = %d, want 0", unlim.Limit())
	}
	if err := unlim.Reserve(1024); err != nil {
		t.Fatalf("unlim.Reserve(1024) err: %v", err)
	}
	if err := unlim.Reserve(1); !errors.Is(err, eval.ErrMemoryLimitExceeded) {
		t.Fatalf("unlim.Reserve(1) exceeding parent = %v, want ErrMemoryLimitExceeded", err)
	}
	unlim.Release(1024)
	if root.Used() != 0 {
		t.Fatalf("root.Used() = %d, want 0", root.Used())
	}

	// Negative arguments and shrink Reallocate edge cases.
	if err := root.Reserve(-1); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("Reserve(-1) = %v, want ErrInvalidArgument", err)
	}
	if err := root.Reallocate(-1, 10); !errors.Is(err, eval.ErrInvalidArgument) {
		t.Fatalf("Reallocate(-1, 10) = %v, want ErrInvalidArgument", err)
	}
	if err := root.Reserve(0); err != nil {
		t.Fatalf("Reserve(0) err: %v", err)
	}
	if err := root.Reserve(500); err != nil {
		t.Fatalf("Reserve(500) err: %v", err)
	}
	if err := root.Reallocate(500, 200); err != nil {
		t.Fatalf("Reallocate shrink err: %v", err)
	}
	if root.Used() != 200 {
		t.Fatalf("root.Used() = %d, want 200", root.Used())
	}
	root.Release(-5)
	root.Release(1000) // clamps to 0
	if root.Used() != 0 {
		t.Fatalf("root.Used() = %d after clamped Release, want 0", root.Used())
	}
}

func TestMemoryAccount_ConcurrentRace(t *testing.T) {
	root := eval.NewMemoryAccount(4096, nil)
	const workers = 8
	const iters = 200

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		child := eval.NewMemoryAccount(2048, root)
		go func() {
			defer wg.Done()
			for j := range iters {
				sz := int64((j%5 + 1) * 128)
				if err := child.Reserve(sz); err == nil {
					if root.Used() > root.Limit() {
						t.Errorf("root used %d > limit %d", root.Used(), root.Limit())
					}
					if err := child.Reallocate(sz, sz+64); err == nil {
						child.Release(sz + 64)
					} else {
						child.Release(sz)
					}
				}
			}
		}()
	}
	wg.Wait()

	if root.Used() != 0 {
		t.Fatalf("root.Used() = %d after concurrent release, want 0", root.Used())
	}
	if root.Peak() > root.Limit() || root.Peak() == 0 {
		t.Fatalf("root.Peak() = %d, limit = %d", root.Peak(), root.Limit())
	}
}
