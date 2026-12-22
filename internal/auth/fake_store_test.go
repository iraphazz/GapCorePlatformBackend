package auth

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// memStore is an in-memory Store for tests.
type memStore struct {
	mu       sync.Mutex
	users    map[string]User
	sessions map[string]Session // by token hash
	invites  map[string]memInvite
	// modules[company][module] = roles that see it
	modules map[string]map[string][]Role
	seq     int
	resets  map[string]memReset
}

type memInvite struct {
	Invite
	hash     string
	accepted bool
}

const testCompany = "c1"

func newMemStore() *memStore {
	return &memStore{
		users:    map[string]User{},
		sessions: map[string]Session{},
		invites:  map[string]memInvite{},
		modules: map[string]map[string][]Role{testCompany: {
			ModuleCRM:      {RoleAdmin, RoleManager, RoleSeller},
			ModuleProspect: {RoleAdmin, RoleManager},
		}},
	}
}

func (m *memStore) addInvite(email string, role Role, token string, exp time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	id := fmt.Sprintf("i%d", m.seq)
	m.invites[id] = memInvite{
		Invite: Invite{ID: id, CompanyID: testCompany, CompanyName: "GapCore", Email: email, Role: role, ExpiresAt: exp},
		hash:   string(HashToken(token)),
	}
}

func (m *memStore) find(pred func(User) bool) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if pred(u) {
			return u, nil
		}
	}
	return User{}, ErrNotFound
}

func (m *memStore) UserByEmail(_ context.Context, email string) (User, error) {
	return m.find(func(u User) bool { return u.Email == email })
}

func (m *memStore) UserByID(_ context.Context, id string) (User, error) {
	return m.find(func(u User) bool { return u.ID == id })
}

func (m *memStore) UserByGoogleSub(_ context.Context, sub string) (User, error) {
	return m.find(func(u User) bool { return sub != "" && u.GoogleSub == sub })
}

func (m *memStore) CreateUser(_ context.Context, u User) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.users {
		if o.Email == u.Email {
			return User{}, ErrEmailTaken
		}
	}
	m.seq++
	u.ID = fmt.Sprintf("u%d", m.seq)
	if u.Status == "" {
		u.Status = "active"
	}
	u.CreatedAt = time.Now()
	m.users[u.ID] = u
	return u, nil
}

func (m *memStore) LinkGoogle(_ context.Context, id string, p GoogleProfile) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[id]
	u.GoogleSub = p.Sub
	if p.Picture != "" {
		u.PictureURL = p.Picture
	}
	m.users[id] = u
	return u, nil
}

func (m *memStore) TouchLogin(context.Context, string) error { return nil }

func (m *memStore) CompanyByID(_ context.Context, id string) (Company, error) {
	if _, ok := m.modules[id]; !ok {
		return Company{}, ErrNotFound
	}
	return Company{ID: id, Name: "GapCore", Slug: "gapcore", Status: "active"}, nil
}

func (m *memStore) ModulesFor(_ context.Context, companyID string, role Role) ([]string, error) {
	out := []string{}
	for _, mod := range Modules {
		if slices.Contains(m.modules[companyID][mod], role) {
			out = append(out, mod)
		}
	}
	return out, nil
}

func (m *memStore) openInvite(pred func(memInvite) bool) (Invite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range m.invites {
		if !i.accepted && i.ExpiresAt.After(time.Now()) && pred(i) {
			return i.Invite, nil
		}
	}
	return Invite{}, ErrNotFound
}

func (m *memStore) InviteByTokenHash(_ context.Context, h []byte) (Invite, error) {
	return m.openInvite(func(i memInvite) bool { return i.hash == string(h) })
}

func (m *memStore) InviteByEmail(_ context.Context, email string) (Invite, error) {
	return m.openInvite(func(i memInvite) bool { return i.Email == email })
}

func (m *memStore) AcceptInvite(ctx context.Context, id string, u User) (User, error) {
	m.mu.Lock()
	i, ok := m.invites[id]
	if !ok || i.accepted {
		m.mu.Unlock()
		return User{}, ErrInviteInvalid
	}
	i.accepted = true
	m.invites[id] = i
	m.mu.Unlock()
	return m.CreateUser(ctx, u)
}

func (m *memStore) CreateSession(_ context.Context, n NewSession) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	s := Session{ID: fmt.Sprintf("s%d", m.seq), UserID: n.UserID, Method: n.Method, Persistent: n.Persistent, ExpiresAt: n.ExpiresAt, LastSeenAt: time.Now()}
	m.sessions[string(n.TokenHash)] = s
	return s, nil
}

func (m *memStore) SessionByTokenHash(_ context.Context, h []byte) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[string(h)]
	if !ok || !s.ExpiresAt.After(time.Now()) {
		return Session{}, ErrNotFound
	}
	return s, nil
}

func (m *memStore) ExtendSession(_ context.Context, id string, exp time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, s := range m.sessions {
		if s.ID == id {
			s.ExpiresAt = exp
			m.sessions[k] = s
		}
	}
	return nil
}

func (m *memStore) DeleteSessionByTokenHash(_ context.Context, h []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, string(h))
	return nil
}

func (m *memStore) DeleteExpiredSessions(context.Context) (int64, error) { return 0, nil }

type fakeGoogle struct {
	profile GoogleProfile
	err     error
}

func (f fakeGoogle) Verify(context.Context, string) (GoogleProfile, error) { return f.profile, f.err }

type memReset struct {
	userID string
	exp    time.Time
	used   bool
}

func (m *memStore) CreatePasswordReset(_ context.Context, userID string, h []byte, exp time.Time, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resets == nil {
		m.resets = map[string]memReset{}
	}
	m.resets[string(h)] = memReset{userID: userID, exp: exp}
	return nil
}

func (m *memStore) PasswordResetEmail(_ context.Context, h []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.resets[string(h)]
	if !ok || r.used || !r.exp.After(time.Now()) {
		return "", ErrNotFound
	}
	return m.users[r.userID].Email, nil
}

func (m *memStore) ConsumePasswordReset(_ context.Context, h []byte, hash string) (User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.resets[string(h)]
	if !ok || r.used || !r.exp.After(time.Now()) {
		return User{}, ErrNotFound
	}
	for k, o := range m.resets {
		if o.userID == r.userID {
			o.used = true
			m.resets[k] = o
		}
	}
	for k, s := range m.sessions {
		if s.UserID == r.userID {
			delete(m.sessions, k)
		}
	}
	u := m.users[r.userID]
	u.PasswordHash = hash
	m.users[r.userID] = u
	return u, nil
}
