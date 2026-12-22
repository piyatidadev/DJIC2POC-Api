package password

import (
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
)

// Bounded runs at most N hashes at a time. Each argon2id call takes
// Params.Memory (64 MiB by default), so ~30 parallel logins would exhaust a
// 2 GB server. Callers wait up to Wait for a slot, then get domain.ErrBusy.
type Bounded struct {
	H    Hasher
	sem  chan struct{}
	wait time.Duration
}

func NewBounded(h Hasher, n int, wait time.Duration) *Bounded {
	if n < 1 {
		n = 1
	}
	return &Bounded{H: h, sem: make(chan struct{}, n), wait: wait}
}

func (b *Bounded) acquire() error {
	select {
	case b.sem <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(b.wait)
	defer t.Stop()
	select {
	case b.sem <- struct{}{}:
		return nil
	case <-t.C:
		return domain.ErrBusy
	}
}

func (b *Bounded) release() { <-b.sem }

func (b *Bounded) Hash(pw string) (string, error) {
	if err := b.acquire(); err != nil {
		return "", err
	}
	defer b.release()
	return b.H.Hash(pw)
}

func (b *Bounded) Verify(pw, encoded string) (bool, error) {
	if err := b.acquire(); err != nil {
		return false, err
	}
	defer b.release()
	return b.H.Verify(pw, encoded)
}
