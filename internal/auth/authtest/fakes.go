// Package authtest provides in-memory fakes of the auth repositories for
// unit tests of the usecase and handler layers.
package authtest

import (
	"bytes"
	"context"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/password"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/usecase"
)

type Users struct {
	mu   sync.Mutex
	byID map[string]domain.User
}

func NewUsers() *Users { return &Users{byID: map[string]domain.User{}} }

func (r *Users) GetByUsername(_ context.Context, username string) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range r.byID {
		if u.Username == username {
			return u, nil
		}
	}
	return domain.User{}, domain.ErrUserNotFound
}

func (r *Users) GetByID(_ context.Context, id string) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.byID[id]
	if !ok {
		return domain.User{}, domain.ErrUserNotFound
	}
	return u, nil
}

func (r *Users) List(context.Context) ([]domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.User, 0, len(r.byID))
	for _, u := range r.byID {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out, nil
}

func (r *Users) Create(ctx context.Context, u domain.User) (domain.User, error) {
	if _, err := r.GetByUsername(ctx, u.Username); err == nil {
		return domain.User{}, domain.ErrUsernameTaken
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	u.ID = uuid.NewString()
	u.CreatedAt, u.UpdatedAt = time.Now(), time.Now()
	r.byID[u.ID] = u
	return u, nil
}

func (r *Users) Update(_ context.Context, u domain.User) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byID[u.ID]; !ok {
		return domain.User{}, domain.ErrUserNotFound
	}
	u.UpdatedAt = time.Now()
	r.byID[u.ID] = u
	return u, nil
}

func (r *Users) Modify(_ context.Context, id string,
	fn func(cur domain.User, activeAdmins int) (domain.User, error)) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.byID[id]
	if !ok {
		return domain.User{}, domain.ErrUserNotFound
	}
	admins := 0
	for _, u := range r.byID {
		if u.Role == domain.RoleAdmin && !u.Disabled {
			admins++
		}
	}
	next, err := fn(cur, admins)
	if err != nil {
		return domain.User{}, err
	}
	next.ID, next.UpdatedAt = cur.ID, time.Now()
	r.byID[id] = next
	return next, nil
}

func (r *Users) TouchLogin(_ context.Context, id string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := r.byID[id]
	u.LastLoginAt = &at
	r.byID[id] = u
	return nil
}

func (r *Users) Count(context.Context) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byID), nil
}

type Tokens struct {
	mu   sync.Mutex
	List []domain.RefreshToken
	Err  error // when set, GetByHash fails with it (simulates a database error)
}

func (r *Tokens) Create(_ context.Context, t domain.RefreshToken) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.ID = uuid.NewString()
	r.List = append(r.List, t)
	return nil
}

func (r *Tokens) GetByHash(_ context.Context, hash []byte) (domain.RefreshToken, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Err != nil {
		return domain.RefreshToken{}, r.Err
	}
	for _, t := range r.List {
		if bytes.Equal(t.TokenHash, hash) {
			return t, nil
		}
	}
	return domain.RefreshToken{}, domain.ErrTokenInvalid
}

func (r *Tokens) Revoke(_ context.Context, id string, at time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, t := range r.List {
		if t.ID == id && t.RevokedAt == nil {
			r.List[i].RevokedAt = &at
			return true, nil
		}
	}
	return false, nil
}

func (r *Tokens) RevokeAllForUser(_ context.Context, userID string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, t := range r.List {
		if t.UserID == userID && t.RevokedAt == nil {
			r.List[i].RevokedAt = &at
		}
	}
	return nil
}

// Active counts unrevoked tokens of a user.
func (r *Tokens) Active(userID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, t := range r.List {
		if t.UserID == userID && t.RevokedAt == nil {
			n++
		}
	}
	return n
}

type Limiter struct {
	mu    sync.Mutex
	Max   int
	Fails map[string]int
}

func (l *Limiter) Locked(_ context.Context, key string) (bool, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Fails[key] >= l.Max {
		return true, 15 * time.Minute, nil
	}
	return false, 0, nil
}

func (l *Limiter) Fail(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.Fails[key]++
	return nil
}

func (l *Limiter) Reset(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.Fails, key)
	return nil
}

type Cutoffs struct {
	mu sync.Mutex
	At map[string]time.Time
}

func (c *Cutoffs) Set(_ context.Context, userID string, at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.At[userID] = at
	return nil
}

func (c *Cutoffs) Get(_ context.Context, userID string) (time.Time, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.At[userID]
	return at, ok, nil
}

type Audit struct {
	mu      sync.Mutex
	Entries []audit.Entry
}

func (a *Audit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Entries = append(a.Entries, e)
	return nil
}

func (a *Audit) Actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.Entries))
	for i, e := range a.Entries {
		out[i] = e.Action
	}
	return out
}

// Env bundles a Service wired to fakes and a controllable clock.
type Env struct {
	Svc       *usecase.Service
	Users     *Users
	Tokens    *Tokens
	Limiter   *Limiter
	IPLimiter *Limiter
	Cutoffs   *Cutoffs
	Audit     *Audit
	Issuer    *token.Issuer
	Now       time.Time
}

func (e *Env) Advance(d time.Duration) { e.Now = e.Now.Add(d) }

const TestKey = "test-key-test-key-test-key-test-key!"

func NewEnv() *Env {
	e := &Env{
		Users:     NewUsers(),
		Tokens:    &Tokens{},
		Limiter:   &Limiter{Max: 5, Fails: map[string]int{}},
		IPLimiter: &Limiter{Max: 20, Fails: map[string]int{}},
		Cutoffs:   &Cutoffs{At: map[string]time.Time{}},
		Audit:     &Audit{},
		Now:       time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC),
	}
	clock := func() time.Time { return e.Now }
	e.Issuer = token.NewIssuer([]byte(TestKey), 15*time.Minute, clock)
	svc, err := usecase.New(usecase.Deps{
		Users: e.Users, Tokens: e.Tokens, Limiter: e.Limiter, IPLimiter: e.IPLimiter,
		Cutoffs: e.Cutoffs, Audit: e.Audit,
		Hasher: password.Hasher{P: password.Fast}, Issuer: e.Issuer,
		RefreshTTL: 7 * 24 * time.Hour, Log: zerolog.Nop(), Now: clock,
	})
	if err != nil {
		panic(err)
	}
	e.Svc = svc
	e.Issuer.SetRevocationCheck(svc.CheckSession)
	return e
}

// AddUser creates a user directly in the fake store.
func (e *Env) AddUser(username string, role domain.Role, pw string) domain.User {
	h, err := password.Hasher{P: password.Fast}.Hash(pw)
	if err != nil {
		panic(err)
	}
	u, err := e.Users.Create(context.Background(), domain.User{Username: username, DisplayName: username, Role: role, PasswordHash: h})
	if err != nil {
		panic(err)
	}
	return u
}
