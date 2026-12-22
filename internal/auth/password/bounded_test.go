package password

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
)

func TestBoundedLimitsConcurrency(t *testing.T) {
	b := NewBounded(Hasher{P: Fast}, 2, time.Second)
	enc, err := b.Hash("pw-pw-pw-pw-pw")
	if err != nil {
		t.Fatal(err)
	}
	var cur, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.acquire(); err != nil {
				t.Error(err)
				return
			}
			n := cur.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			cur.Add(-1)
			b.release()
		}()
	}
	wg.Wait()
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency = %d, want <= 2", peak.Load())
	}
	if ok, err := b.Verify("pw-pw-pw-pw-pw", enc); err != nil || !ok {
		t.Fatalf("verify: %v %v", ok, err)
	}
}

func TestBoundedReturnsBusy(t *testing.T) {
	b := NewBounded(Hasher{P: Fast}, 1, 20*time.Millisecond)
	if err := b.acquire(); err != nil {
		t.Fatal(err)
	}
	defer b.release()
	if _, err := b.Verify("x", "y"); !errors.Is(err, domain.ErrBusy) {
		t.Fatalf("err = %v, want server_busy", err)
	}
}
