package web

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

const testPassword = "correct horse battery"

// blockWrites makes every save of file fail, root included, while leaving it readable: WriteAtomic can't
// create its temporary file where a non-empty folder already sits.
func blockWrites(t *testing.T, s *Store, file string) (unblock func()) {
	t.Helper()
	temporary := filepath.Join(s.Dir, file) + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.MkdirAll(filepath.Join(temporary, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() { os.RemoveAll(temporary) }
}

func TestFailedLoginWritesAreErrors(t *testing.T) {
	s, _ := OpenStore(t.TempDir())
	if _, err := s.SetPassword("ada", testPassword, ""); err != nil {
		t.Fatal(err)
	}
	unblock := blockWrites(t, s, "users.json")
	if _, err := s.SetPassword("ada", "another long password", ""); err == nil {
		t.Error("a password that wasn't saved was reported as changed")
	}
	if _, err := s.SetAccess("ada", Member, nil); err == nil {
		t.Error("access that wasn't saved was reported as changed")
	}
	if _, err := s.Remove("ada"); err == nil {
		t.Error("a removal that wasn't saved was reported as done")
	}
	unblock()
	if !s.CheckPassword("ada", testPassword) || !s.Users()["ada"].Admin() {
		t.Error("the login changed although every write failed")
	}
	if export, _ := s.Export(); len(export.Removed) != 0 {
		t.Error("a failed removal left its tombstone behind")
	}
}

func TestInviteSurvivesAFailedSignup(t *testing.T) {
	s, _ := OpenStore(t.TempDir())
	invite := s.MakeRoleInvite("ada", Member, []string{"notes"})

	unblock := blockWrites(t, s, "users.json")
	if _, err := s.RedeemInvite(invite, "mo", testPassword); err == nil {
		t.Fatal("a login that wasn't saved was reported as created")
	}
	unblock()
	if !s.InviteValid(invite) {
		t.Fatal("the invite was spent on a signup that failed")
	}

	unblock = blockWrites(t, s, "used-invites.json")
	if _, err := s.RedeemInvite(invite, "mo", testPassword); err == nil {
		t.Fatal("an invite that couldn't be marked used was accepted")
	}
	unblock()
	if _, exists := s.Users()["mo"]; exists {
		t.Fatal("a login was created from an invite that wasn't marked used")
	}

	u, err := s.RedeemInvite(invite, "mo", testPassword)
	if err != nil || u.Admin() {
		t.Fatalf("redeeming after the failures: %+v %v", u, err)
	}
	if _, err := s.RedeemInvite(invite, "sam", testPassword); !errors.Is(err, ErrInviteSpent) {
		t.Fatalf("second use of an invite: %v", err)
	}
}

func TestConcurrentRedemptionIsSingleUse(t *testing.T) {
	const attempts = 8
	s, _ := OpenStore(t.TempDir())
	invite := s.MakeInvite("ada")
	results := make([]error, attempts)
	var wait sync.WaitGroup
	for i := range attempts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, results[i] = s.RedeemInvite(invite, "user"+string(rune('a'+i)), testPassword)
		}()
	}
	wait.Wait()
	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
		}
	}
	if succeeded != 1 || len(s.Users()) != 1 {
		t.Fatalf("%d of %d redemptions succeeded, %d logins", succeeded, attempts, len(s.Users()))
	}
}

func TestRevocationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenStore(dir)
	ada, _ := s.SetPassword("ada", testPassword, "")
	mo, _ := s.SetPassword("mo", testPassword, "ada")
	adaSession := sessionValue(s, "ada", ada.Gen)
	moSession := sessionValue(s, "mo", mo.Gen)
	invite := s.MakeInvite("ada")
	if _, err := s.RedeemInvite(invite, "sam", testPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPassword("ada", "another long password", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remove("mo"); err != nil {
		t.Fatal(err)
	}

	restarted, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.SessionUser(adaSession) != "" {
		t.Error("a session from before a password change works after restart")
	}
	if restarted.SessionUser(moSession) != "" {
		t.Error("a removed user's session works after restart")
	}
	if restarted.InviteValid(invite) {
		t.Error("a used invite works again after restart")
	}
}

func sessionValue(s *Store, name string, generation int) string {
	cookie := s.SessionCookie(name, generation)
	for i := range cookie {
		if cookie[i] == ';' {
			return cookie[:i]
		}
	}
	return cookie
}
