// Package portalaccess owns the persisted viewer identities and sessions.
package portalaccess

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

var (
	ErrUnavailable    = errors.New("portal unavailable")
	ErrInvalid        = errors.New("invalid request")
	ErrExists         = errors.New("user exists")
	ErrNotFound       = errors.New("not found")
	ErrAuthentication = errors.New("authentication failed")
)

const maxBytes = 4 << 20

var usernamePattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{2,63}$`)

type User struct {
	ID             string    `json:"id"`
	Username       string    `json:"username"`
	Enabled        bool      `json:"enabled"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	ActiveSessions int       `json:"active_sessions"`
}
type userRecord struct {
	User         User   `json:"user"`
	PasswordHash string `json:"password_hash"`
	Generation   uint64 `json:"generation"`
}
type sessionRecord struct {
	UserID     string    `json:"user_id"`
	Generation uint64    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}
type state struct {
	Version  int                      `json:"version"`
	Secret   []byte                   `json:"secret"`
	Users    map[string]userRecord    `json:"users"`
	Sessions map[string]sessionRecord `json:"sessions"`
	Labels   map[string]string        `json:"labels"`
}
type Store struct {
	mu                          sync.Mutex
	path                        string
	authDir                     string
	lock                        *os.File
	data                        state
	initialized, failed, closed bool
	now                         func() time.Time
	write                       func(string, []byte) error
	afterVerify                 func()
	diskHash                    [sha256.Size]byte
}

func New(configPath, authDir string) *Store {
	s := &Store{authDir: authDir, now: time.Now, write: writeProtected}
	if configPath != "" {
		if p, e := filepath.Abs(configPath); e == nil {
			s.path = filepath.Join(filepath.Dir(p), ".portal-access-state.json")
		}
	}
	return s
}
func random(n int) (string, error) {
	b := make([]byte, n)
	if _, e := io.ReadFull(rand.Reader, b); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func digest(v string) string      { b := sha256.Sum256([]byte(v)); return hex.EncodeToString(b[:]) }
func validPassword(p string) bool { return utf8.ValidString(p) && len(p) >= 12 && len(p) <= 72 }
func normalize(u string) string   { return strings.ToLower(strings.TrimSpace(u)) }
func (s *Store) initLocked() error {
	if s.closed || s.failed {
		return ErrUnavailable
	}
	if s.initialized {
		if checkLock(s.lock, s.path+".lock") != nil {
			s.failed = true
			return ErrUnavailable
		}
		b, e := readProtected(s.path, maxBytes)
		if e != nil || sha256.Sum256(b) != s.diskHash {
			s.failed = true
			return ErrUnavailable
		}
		return nil
	}
	s.initialized = true
	if s.path == "" || s.authDir == "" {
		s.failed = true
		return ErrUnavailable
	}
	if s.authDir != "" {
		a, e := filepath.Abs(s.authDir)
		if e != nil {
			s.failed = true
			return ErrUnavailable
		}
		a, e = filepath.EvalSymlinks(a)
		if e != nil {
			s.failed = true
			return ErrUnavailable
		}
		d, e := filepath.EvalSymlinks(filepath.Dir(s.path))
		if e != nil {
			s.failed = true
			return ErrUnavailable
		}
		rel, e := filepath.Rel(a, d)
		if e != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			s.failed = true
			return ErrUnavailable
		}
	}
	l, e := lockStore(s.path + ".lock")
	if e != nil {
		s.failed = true
		return ErrUnavailable
	}
	s.lock = l
	b, e := readProtected(s.path, maxBytes)
	if errors.Is(e, os.ErrNotExist) {
		secret := make([]byte, 32)
		if _, e = io.ReadFull(rand.Reader, secret); e == nil {
			s.data = state{Version: 1, Secret: secret, Users: map[string]userRecord{}, Sessions: map[string]sessionRecord{}, Labels: map[string]string{}}
			e = s.persistLocked(s.data)
		}
	} else if e == nil {
		e = json.Unmarshal(b, &s.data)
		if e == nil {
			e = validateState(s.data)
		}
		if e == nil {
			s.diskHash = sha256.Sum256(b)
		}
	}
	if e != nil {
		s.failed = true
		return ErrUnavailable
	}
	return nil
}
func validateState(d state) error {
	if d.Version != 1 || len(d.Secret) != 32 || d.Users == nil || d.Sessions == nil || d.Labels == nil || len(d.Users) > 128 || len(d.Sessions) > 1024 || len(d.Labels) > 256 {
		return ErrUnavailable
	}
	names := map[string]bool{}
	counts := map[string]int{}
	for id, u := range d.Users {
		if id == "" || u.User.ID != id || !usernamePattern.MatchString(u.User.Username) || names[u.User.Username] || u.Generation == 0 {
			return ErrUnavailable
		}
		if cost, e := bcrypt.Cost([]byte(u.PasswordHash)); e != nil || cost != bcrypt.DefaultCost {
			return ErrUnavailable
		}
		names[u.User.Username] = true
	}
	for k, v := range d.Sessions {
		u, ok := d.Users[v.UserID]
		_, hexErr := hex.DecodeString(k)
		if len(k) != 64 || hexErr != nil || !ok || v.Generation != u.Generation || !u.User.Enabled || v.ExpiresAt.IsZero() {
			return ErrUnavailable
		}
		counts[v.UserID]++
		if counts[v.UserID] > 16 {
			return ErrUnavailable
		}
	}
	for ref, label := range d.Labels {
		decoded, err := base64.RawURLEncoding.DecodeString(ref)
		if err != nil || len(decoded) != sha256.Size || !validLabel(label) || label == "" {
			return ErrUnavailable
		}
	}
	return nil
}
func validLabel(label string) bool {
	if !utf8.ValidString(label) || utf8.RuneCountInString(label) > 64 {
		return false
	}
	for _, r := range label {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
func clone(d state) state {
	n := state{Version: d.Version, Secret: append([]byte(nil), d.Secret...), Users: map[string]userRecord{}, Sessions: map[string]sessionRecord{}, Labels: map[string]string{}}
	for k, v := range d.Users {
		n.Users[k] = v
	}
	for k, v := range d.Sessions {
		n.Sessions[k] = v
	}
	for k, v := range d.Labels {
		n.Labels[k] = v
	}
	return n
}
func (s *Store) persistLocked(d state) error {
	b, e := json.Marshal(d)
	if e != nil || len(b) > maxBytes {
		return ErrUnavailable
	}
	if e = s.write(s.path, b); e != nil {
		s.failed = true
		return ErrUnavailable
	}
	s.diskHash = sha256.Sum256(b)
	return nil
}
func (s *Store) commit(d state) error {
	if e := s.persistLocked(d); e != nil {
		return e
	}
	s.data = d
	return nil
}
func prune(d *state, now time.Time) {
	for k, v := range d.Sessions {
		if !now.Before(v.ExpiresAt) {
			delete(d.Sessions, k)
		}
	}
}
func revoke(d *state, id string) {
	for k, v := range d.Sessions {
		if v.UserID == id {
			delete(d.Sessions, k)
		}
	}
}
func count(d state, id string, now time.Time) int {
	n := 0
	for _, v := range d.Sessions {
		if v.UserID == id && now.Before(v.ExpiresAt) {
			n++
		}
	}
	return n
}
func public(d state, u userRecord, now time.Time) User {
	v := u.User
	v.ActiveSessions = count(d, v.ID, now)
	return v
}
func (s *Store) List() ([]User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return nil, e
	}
	out := []User{}
	for _, u := range s.data.Users {
		out = append(out, public(s.data, u, s.now()))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out, nil
}
func (s *Store) Create(name, password string) (User, error) {
	name = normalize(name)
	if !usernamePattern.MatchString(name) || !validPassword(password) {
		return User{}, ErrInvalid
	}
	hash, e := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if e != nil {
		return User{}, ErrUnavailable
	}
	id, e := random(16)
	if e != nil {
		return User{}, ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e = s.initLocked(); e != nil {
		return User{}, e
	}
	d := clone(s.data)
	if len(d.Users) >= 128 {
		return User{}, ErrUnavailable
	}
	for _, u := range d.Users {
		if u.User.Username == name {
			return User{}, ErrExists
		}
	}
	now := s.now().UTC()
	u := userRecord{User: User{ID: id, Username: name, Enabled: true, CreatedAt: now, UpdatedAt: now}, PasswordHash: string(hash), Generation: 1}
	d.Users[id] = u
	if e = s.commit(d); e != nil {
		return User{}, e
	}
	return public(d, u, now), nil
}
func (s *Store) Enable(id string, enabled bool) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return User{}, e
	}
	d := clone(s.data)
	u, ok := d.Users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	if u.User.Enabled != enabled {
		u.User.Enabled = enabled
		u.User.UpdatedAt = s.now().UTC()
		u.Generation++
		revoke(&d, id)
		d.Users[id] = u
		if e := s.commit(d); e != nil {
			return User{}, e
		}
	}
	return public(d, u, s.now()), nil
}
func (s *Store) Reset(id, password string) error {
	if !validPassword(password) {
		return ErrInvalid
	}
	hash, e := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if e != nil {
		return ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e = s.initLocked(); e != nil {
		return e
	}
	d := clone(s.data)
	u, ok := d.Users[id]
	if !ok {
		return ErrNotFound
	}
	u.PasswordHash = string(hash)
	u.Generation++
	u.User.UpdatedAt = s.now().UTC()
	revoke(&d, id)
	d.Users[id] = u
	return s.commit(d)
}
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return e
	}
	d := clone(s.data)
	if _, ok := d.Users[id]; !ok {
		return ErrNotFound
	}
	delete(d.Users, id)
	revoke(&d, id)
	return s.commit(d)
}

var dummyHash = []byte("$2a$10$7EqJtq98hPqEX7fNZaFWoO5u6FJ0yOOnU1XK6TDs2iB6p/R1aM8Oe")

func (s *Store) Login(name, password string) (string, User, time.Time, error) {
	name = normalize(name)
	s.mu.Lock()
	if e := s.initLocked(); e != nil {
		s.mu.Unlock()
		return "", User{}, time.Time{}, e
	}
	var u userRecord
	for _, v := range s.data.Users {
		if v.User.Username == name {
			u = v
			break
		}
	}
	hash := dummyHash
	if u.User.ID != "" {
		hash = []byte(u.PasswordHash)
	}
	s.mu.Unlock()
	checkPassword := password
	if !validPassword(password) {
		checkPassword = "invalid-password-for-bcrypt"
	}
	e := bcrypt.CompareHashAndPassword(hash, []byte(checkPassword))
	if e != nil || !validPassword(password) || !u.User.Enabled {
		return "", User{}, time.Time{}, ErrAuthentication
	}
	if s.afterVerify != nil {
		s.afterVerify()
	}
	token, e := random(32)
	if e != nil {
		return "", User{}, time.Time{}, ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e = s.initLocked(); e != nil {
		return "", User{}, time.Time{}, e
	}
	current, ok := s.data.Users[u.User.ID]
	if !ok || !current.User.Enabled || current.Generation != u.Generation {
		return "", User{}, time.Time{}, ErrAuthentication
	}
	d := clone(s.data)
	now := s.now().UTC()
	prune(&d, now)
	if len(d.Sessions) >= 1024 || count(d, u.User.ID, now) >= 16 {
		return "", User{}, time.Time{}, ErrUnavailable
	}
	expiry := now.Add(8 * time.Hour)
	d.Sessions[digest(token)] = sessionRecord{UserID: u.User.ID, Generation: u.Generation, ExpiresAt: expiry}
	if e = s.commit(d); e != nil {
		return "", User{}, time.Time{}, e
	}
	return token, public(d, current, now), expiry, nil
}
func (s *Store) Session(token string) (User, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return User{}, time.Time{}, e
	}
	r, ok := s.data.Sessions[digest(token)]
	u, found := s.data.Users[r.UserID]
	if !ok || !found || !u.User.Enabled || u.Generation != r.Generation || !s.now().Before(r.ExpiresAt) {
		return User{}, time.Time{}, ErrAuthentication
	}
	return public(s.data, u, s.now()), r.ExpiresAt, nil
}
func (s *Store) Logout(token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return e
	}
	d := clone(s.data)
	r, ok := d.Sessions[digest(token)]
	if !ok || !s.now().Before(r.ExpiresAt) {
		return ErrAuthentication
	}
	delete(d.Sessions, digest(token))
	return s.commit(d)
}
func (s *Store) References(ids []string) (map[string]string, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.initialized {
		if s.path == "" {
			return nil, nil, ErrUnavailable
		}
		if _, err := os.Lstat(s.path); err != nil {
			return nil, nil, ErrUnavailable
		}
	}
	if e := s.initLocked(); e != nil {
		return nil, nil, e
	}
	refs := map[string]string{}
	labels := map[string]string{}
	for _, id := range ids {
		h := hmac.New(sha256.New, s.data.Secret)
		_, _ = h.Write([]byte(id))
		ref := base64.RawURLEncoding.EncodeToString(h.Sum(nil))
		refs[id] = ref
		labels[ref] = s.data.Labels[ref]
	}
	return refs, labels, nil
}
func (s *Store) SetLabel(ref, label string) error {
	if !validLabel(label) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.initLocked(); e != nil {
		return e
	}
	d := clone(s.data)
	if label == "" {
		delete(d.Labels, ref)
	} else {
		if _, ok := d.Labels[ref]; !ok && len(d.Labels) >= 256 {
			return ErrUnavailable
		}
		d.Labels[ref] = label
	}
	return s.commit(d)
}
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.lock != nil {
		e := s.lock.Close()
		s.lock = nil
		return e
	}
	return nil
}

// UpdateAuthDir fails the store closed if a reload changes its isolation boundary.
func (s *Store) UpdateAuthDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authDir != dir {
		if s.initialized {
			s.failed = true
		} else {
			s.authDir = dir
		}
	}
}
