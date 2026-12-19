package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sparkstonepdx/nook/internal/config"
	"github.com/sparkstonepdx/nook/internal/names"
	"github.com/sparkstonepdx/nook/internal/scrypt"
)

const (
	sessionDays       = 30
	inviteHours       = 24
	maxStateFileBytes = 4 << 20
)

// Store keeps dashboard users, the signing secret and used invites in the web user's own folder.
type Store struct {
	Dir    string
	mu     sync.Mutex
	secret []byte
	// OnChange runs (in its own goroutine) after a login is added, changed or removed: linked servers hear of it.
	OnChange func()
}

type User struct {
	Salt      string `json:"salt"`
	Hash      string `json:"hash"`
	Gen       int    `json:"gen"`
	Created   string `json:"created"`
	InvitedBy string `json:"invitedBy"`
	// Role is "" (an admin: the whole dashboard, every app) or "member": no dashboard, only the sites of Apps.
	Role string   `json:"role,omitempty"`
	Apps []string `json:"apps,omitempty"`
	// Updated is when this login last changed, which decides between linked servers' copies (RFC 3339, UTC).
	Updated string `json:"updated,omitempty"`
}

const Member = "member"

var (
	ErrInviteSpent = errors.New("invite already used or expired")
	ErrNameTaken   = errors.New("username taken")
)

func (u User) Admin() bool { return u.Role != Member }

// CanUse: whether u may open the sites of app when its login switch is on.
func (u User) CanUse(app string) bool { return u.Admin() || slices.Contains(u.Apps, app) }

// readNoFollow refuses symlinks, so even root reading this folder can't be pointed elsewhere.
func readNoFollow(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxStateFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxStateFileBytes {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxStateFileBytes)
	}
	return b, nil
}

// readState fills into from a JSON file in the store's folder. A file that isn't there yet, or is empty (a write
// cut short by losing power), is empty state; one that can't be read or parsed is an error, so nothing is ever
// saved over it.
func (s *Store) readState(file string, into any) error {
	b, err := readNoFollow(filepath.Join(s.Dir, file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, into); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func OpenStore(dir string) (*Store, error) {
	os.MkdirAll(dir, 0o700)
	s := &Store{Dir: dir}
	path := filepath.Join(dir, "secret")
	b, err := readNoFollow(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		key := make([]byte, 32)
		rand.Read(key)
		b = []byte(hex.EncodeToString(key))
		if err := config.WriteAtomic(path, b, 0o600); err != nil {
			return nil, err
		}
	}
	s.secret = []byte(strings.TrimSpace(string(b)))
	return s, nil
}

func (s *Store) users() (map[string]User, error) {
	m := map[string]User{}
	return m, s.readState("users.json", &m)
}

func (s *Store) saveUsers(m map[string]User) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	return config.WriteAtomic(filepath.Join(s.Dir, "users.json"), b, 0o600)
}

// Users is every login. When they can't be read it's none, so nobody is let in, and the reason is logged.
func (s *Store) Users() map[string]User {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.users()
	if err != nil {
		log.Printf("reading logins: %v", err)
		return map[string]User{}
	}
	return m
}

// HasUsers errors when the logins can't be read: that isn't the same as there being none.
func (s *Store) HasUsers() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.users()
	return len(m) > 0, err
}

func hashPassword(pw, salt string) string {
	k, _ := scrypt.Key([]byte(pw), []byte(salt), 16384, 8, 1, 64) // Node scryptSync defaults
	return hex.EncodeToString(k)
}

func (s *Store) CheckPassword(name, pw string) bool {
	u, ok := s.Users()[name]
	salt := u.Salt
	if !ok {
		salt = strings.Repeat("0", 32) // same work for unknown users: timing doesn't reveal names
	}
	h := hashPassword(pw, salt)
	return ok && subtle.ConstantTimeCompare([]byte(h), []byte(u.Hash)) == 1
}

func withPassword(previous User, existed bool, pw, invitedBy string) User {
	salt := make([]byte, 16)
	rand.Read(salt)
	u := User{Salt: hex.EncodeToString(salt), Gen: previous.Gen + 1, Created: previous.Created, InvitedBy: previous.InvitedBy, Role: previous.Role, Apps: previous.Apps, Updated: stamp()}
	u.Hash = hashPassword(pw, u.Salt)
	if !existed {
		u.Created, u.InvitedBy = time.Now().UTC().Format(time.RFC3339), invitedBy
	}
	return u
}

// SetPassword creates or updates a user; bumping Gen logs out their other sessions.
func (s *Store) SetPassword(name, pw, invitedBy string) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.users()
	if err != nil {
		return User{}, err
	}
	previous, existed := m[name]
	u := withPassword(previous, existed, pw, invitedBy)
	m[name] = u
	if err := s.saveUsers(m); err != nil {
		return User{}, err
	}
	s.forgetRemoved(name)
	s.changed()
	return u, nil
}

// SetAccess makes name an admin (role "") or a member who may use apps. False if there's no such user.
func (s *Store) SetAccess(name, role string, apps []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.users()
	if err != nil {
		return false, err
	}
	u, ok := m[name]
	if !ok {
		return false, nil
	}
	u.Role, u.Apps = role, nil
	if role == Member {
		u.Apps = cleanApps(apps)
	}
	u.Updated = stamp()
	m[name] = u
	if err := s.saveUsers(m); err != nil {
		return false, err
	}
	s.changed()
	return true, nil
}

func cleanApps(apps []string) []string {
	out := []string{}
	for _, a := range apps {
		if names.App(a) && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// Remove writes the tombstone before the login goes, so a failure never leaves a removal linked servers can undo.
// False if there's no such user.
func (s *Store) Remove(name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.users()
	if err != nil {
		return false, err
	}
	if _, ok := m[name]; !ok {
		return false, nil
	}
	tombstones, err := s.removed()
	if err != nil {
		return false, err
	}
	before := maps.Clone(tombstones)
	tombstones[name] = stamp()
	if err := s.saveRemoved(tombstones); err != nil {
		return false, err
	}
	delete(m, name)
	if err := s.saveUsers(m); err != nil {
		s.saveRemoved(before)
		return false, err
	}
	s.changed()
	return true, nil
}

func (s *Store) mac(msg string) string {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// Session cookie: user.gen.expiresMillis.hmac (same format as the earlier Node server).
func (s *Store) SessionCookie(name string, gen int) string {
	payload := fmt.Sprintf("%s.%d.%d", name, gen, time.Now().Add(sessionDays*24*time.Hour).UnixMilli())
	return fmt.Sprintf("sess=%s.%s; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=%d", payload, s.mac(payload), sessionDays*86400)
}

const ClearCookie = "sess=; Path=/; HttpOnly; Secure; SameSite=Strict; Max-Age=0"

func (s *Store) SessionUser(cookie string) string {
	var v string
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "sess=") {
			v = strings.TrimPrefix(part, "sess=")
		}
	}
	f := strings.Split(v, ".")
	if len(f) != 4 {
		return ""
	}
	payload := f[0] + "." + f[1] + "." + f[2]
	if subtle.ConstantTimeCompare([]byte(f[3]), []byte(s.mac(payload))) != 1 {
		return ""
	}
	exp, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || exp < time.Now().UnixMilli() {
		return ""
	}
	u, ok := s.Users()[f[0]]
	if !ok || strconv.Itoa(u.Gen) != f[1] {
		return ""
	}
	return f[0]
}

// Invites are signed, so `nook-admin invite` (root) can mint one without writing to this folder.
// Format: base64url(expiresUnix|by|nonce[|role|apps]).mac; used nonces are remembered until they expire.
// Without a role it makes an admin; a member invite carries the apps, comma-separated.
func (s *Store) MakeInvite(by string) string { return s.MakeRoleInvite(by, "", nil) }

func (s *Store) MakeRoleInvite(by, role string, apps []string) string {
	nonce := make([]byte, 12)
	rand.Read(nonce)
	raw := fmt.Sprintf("%d|%s|%s", time.Now().Add(inviteHours*time.Hour).Unix(), by, hex.EncodeToString(nonce))
	if role == Member {
		raw += "|" + Member + "|" + strings.Join(cleanApps(apps), ",")
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(raw))
	return payload + "." + s.mac("invite:"+payload)
}

type invite struct {
	By, Nonce string
	Expires   int64
	Role      string
	Apps      []string
}

func (s *Store) checkInvite(tok string) (*invite, bool) {
	i := strings.LastIndexByte(tok, '.')
	if i <= 0 || subtle.ConstantTimeCompare([]byte(tok[i+1:]), []byte(s.mac("invite:"+tok[:i]))) != 1 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(tok[:i])
	if err != nil {
		return nil, false
	}
	f := strings.Split(string(raw), "|")
	if len(f) != 3 && len(f) != 5 {
		return nil, false
	}
	exp, _ := strconv.ParseInt(f[0], 10, 64)
	if exp < time.Now().Unix() {
		return nil, false
	}
	used, err := s.usedInvites()
	if err != nil {
		log.Printf("reading used invites: %v", err)
		return nil, false
	}
	if _, ok := used[f[2]]; ok {
		return nil, false
	}
	inv := &invite{By: f[1], Nonce: f[2], Expires: exp}
	if len(f) == 5 && f[3] == Member {
		inv.Role, inv.Apps = Member, cleanApps(strings.Split(f[4], ","))
	}
	return inv, true
}

func (s *Store) usedInvites() (map[string]int64, error) {
	m := map[string]int64{}
	return m, s.readState("used-invites.json", &m)
}

func (s *Store) InviteValid(tok string) bool { _, ok := s.checkInvite(tok); return ok }

func (s *Store) saveUsedInvites(m map[string]int64) error {
	b, _ := json.Marshal(m)
	return config.WriteAtomic(filepath.Join(s.Dir, "used-invites.json"), b, 0o600)
}

// RedeemInvite spends the invite and creates its login (with the invite's role) as one step: the invite is
// marked used first, and handed back if the login can't be saved.
func (s *Store) RedeemInvite(tok, name, pw string) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.checkInvite(tok)
	if !ok {
		return User{}, ErrInviteSpent
	}
	m, err := s.users()
	if err != nil {
		return User{}, err
	}
	if _, taken := m[name]; taken {
		return User{}, ErrNameTaken
	}
	used, err := s.usedInvites()
	if err != nil {
		return User{}, err
	}
	now := time.Now().Unix()
	maps.DeleteFunc(used, func(_ string, expires int64) bool { return expires < now })
	before := maps.Clone(used)
	used[inv.Nonce] = inv.Expires
	if err := s.saveUsedInvites(used); err != nil {
		return User{}, err
	}
	u := withPassword(User{}, false, pw, inv.By)
	u.Role, u.Apps = inv.Role, inv.Apps
	m[name] = u
	if err := s.saveUsers(m); err != nil {
		s.saveUsedInvites(before)
		return User{}, err
	}
	s.forgetRemoved(name)
	s.changed()
	return u, nil
}
