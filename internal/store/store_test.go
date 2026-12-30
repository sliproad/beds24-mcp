package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The tests work on a real SQLite file in a temporary folder, not on a
// stand-in: the rules they check (one use only, cascading deletes, two
// requests racing) are enforced by the database itself.

var ctx = context.Background()

// t0 is "now" at the start of each test.
var t0 = time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "data", "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// signIn stores what a completed connect page stores: an account, a grant
// and a one-time code. name keeps the rows of several sign-ins apart.
func signIn(t *testing.T, s *Store, name string) (Account, Grant, AuthCode) {
	t.Helper()
	account := Account{ID: "acct_" + name, VendorAccount: "owner-" + name, Credentials: "v1.sealed-" + name, CreatedAt: t0}
	grant := Grant{
		ID: "grant_" + name, AccountID: account.ID, ClientID: "client_" + name, ClientName: "Test app",
		Scopes: []string{"bookings:read", "bookings:write"}, Resource: "https://connector.test/mcp", CreatedAt: t0,
	}
	code := AuthCode{
		Hash: "codehash_" + name, GrantID: grant.ID, ClientID: grant.ClientID,
		RedirectURI: "https://app.test/callback", CodeChallenge: "challenge", ExpiresAt: t0.Add(2 * time.Minute),
	}
	if err := s.CreateSignIn(ctx, account, grant, code); err != nil {
		t.Fatal(err)
	}
	return account, grant, code
}

// pair builds a token pair with the lifetimes the server uses.
func pair(name string, issued time.Time) TokenPair {
	return TokenPair{
		AccessHash: "access_" + name, AccessExpires: issued.Add(time.Hour),
		RefreshHash: "refresh_" + name, RefreshExpires: issued.Add(30 * 24 * time.Hour),
	}
}

func TestDatabaseFilesArePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	signIn(t, s, "a") // a write, so that SQLite creates its helper files

	// The database and SQLite's two helper files hold the same data, so all
	// three must be readable by the server's user only.
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Errorf("%s: %v", filepath.Base(name), err)
			continue
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s has permissions %o, want 600", filepath.Base(name), mode)
		}
	}
	folder, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if mode := folder.Mode().Perm(); mode != 0o700 {
		t.Errorf("the data folder has permissions %o, want 700", mode)
	}
}

func TestDataSurvivesARestart(t *testing.T) {
	// On Fly.io the database lives on a volume and the server restarts on
	// every deploy. A connected account must still be connected afterwards.
	path := filepath.Join(t.TempDir(), "test.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, grant, _ := signIn(t, first, "a")
	if err := first.SaveTokens(ctx, grant.ID, pair("1", t0)); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	found, _, err := second.LookupAccessToken(ctx, "access_1", t0)
	if err != nil || found.AccountID != "acct_a" {
		t.Errorf("after reopening: grant %+v, %v", found, err)
	}
}

func TestRegisteredClients(t *testing.T) {
	s := openTestStore(t)
	want := Client{ID: "client_1", Name: "Test app", RedirectURIs: []string{"https://app.test/cb", "http://localhost/callback"}, CreatedAt: t0}
	if err := s.CreateClient(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetClient(ctx, "client_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != want.Name || len(got.RedirectURIs) != 2 || got.RedirectURIs[1] != want.RedirectURIs[1] || !got.CreatedAt.Equal(t0) {
		t.Errorf("GetClient = %+v", got)
	}
	if _, err := s.GetClient(ctx, "client_unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown client: %v, want ErrNotFound", err)
	}
	// Registering the same id twice is an error, not an overwrite: nobody
	// may replace another app's return addresses.
	if err := s.CreateClient(ctx, Client{ID: "client_1", RedirectURIs: []string{"https://attacker.test/cb"}, CreatedAt: t0}); err == nil {
		t.Error("a second registration with the same id replaced the first")
	}
}

func TestAuthorizationCodeWorksOnce(t *testing.T) {
	s := openTestStore(t)
	_, grant, code := signIn(t, s, "a")

	if _, _, err := s.RedeemAuthCode(ctx, "codehash_unknown", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown code: %v, want ErrNotFound", err)
	}

	gotCode, gotGrant, err := s.RedeemAuthCode(ctx, code.Hash, t0.Add(time.Minute))
	if err != nil {
		t.Fatalf("first use: %v", err)
	}
	if gotGrant.ID != grant.ID || gotGrant.AccountID != "acct_a" || len(gotGrant.Scopes) != 2 ||
		gotCode.CodeChallenge != "challenge" || gotCode.RedirectURI != code.RedirectURI {
		t.Errorf("first use returned %+v and %+v", gotCode, gotGrant)
	}
	// The first use led to tokens.
	if err := s.SaveTokens(ctx, grant.ID, pair("1", t0)); err != nil {
		t.Fatal(err)
	}

	// Second use: refused, and the tokens from the first use are gone too.
	if _, _, err := s.RedeemAuthCode(ctx, code.Hash, t0.Add(time.Minute)); !errors.Is(err, ErrReused) {
		t.Errorf("second use: %v, want ErrReused", err)
	}
	if _, _, err := s.LookupAccessToken(ctx, "access_1", t0.Add(time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Errorf("access token after the code was reused: %v, want ErrNotFound", err)
	}
}

func TestAuthorizationCodeExpires(t *testing.T) {
	s := openTestStore(t)
	_, _, code := signIn(t, s, "a")

	// At the expiry time itself the code is already too old.
	if _, _, err := s.RedeemAuthCode(ctx, code.Hash, code.ExpiresAt); !errors.Is(err, ErrExpired) {
		t.Errorf("at expiry: %v, want ErrExpired", err)
	}
	// An expired attempt does not count as a use, so it revokes nothing.
	if _, _, err := s.RedeemAuthCode(ctx, code.Hash, code.ExpiresAt.Add(-time.Second)); err != nil {
		t.Errorf("one second before expiry, after a late attempt: %v", err)
	}
}

func TestAccessTokenLookup(t *testing.T) {
	s := openTestStore(t)
	_, grant, _ := signIn(t, s, "a")
	if err := s.SaveTokens(ctx, grant.ID, pair("1", t0)); err != nil {
		t.Fatal(err)
	}

	found, expires, err := s.LookupAccessToken(ctx, "access_1", t0.Add(59*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if found.AccountID != "acct_a" || found.Resource != grant.Resource || !expires.Equal(t0.Add(time.Hour)) {
		t.Errorf("LookupAccessToken = %+v, expires %v", found, expires)
	}

	if _, _, err := s.LookupAccessToken(ctx, "access_1", t0.Add(time.Hour)); !errors.Is(err, ErrExpired) {
		t.Errorf("at expiry: %v, want ErrExpired", err)
	}
	// A refresh token is long-lived and only ever meant for the token
	// endpoint. It must not open the MCP endpoint.
	if _, _, err := s.LookupAccessToken(ctx, "refresh_1", t0); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refresh token used as an access token: %v, want ErrNotFound", err)
	}
}

func TestRefreshTokenRotation(t *testing.T) {
	const grace = 60 * time.Second
	s := openTestStore(t)
	_, grant, _ := signIn(t, s, "a")
	if err := s.SaveTokens(ctx, grant.ID, pair("1", t0)); err != nil {
		t.Fatal(err)
	}
	rotate := func(old, client string, at time.Time, next string) error {
		_, err := s.RotateRefreshToken(ctx, old, client, at, grace, pair(next, at))
		return err
	}

	// Another app presents the token: refused, and (this matters) the token
	// is not used up, so the app it belongs to is not locked out.
	if err := rotate("refresh_1", "client_other", t0, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("another app's attempt: %v, want ErrNotFound", err)
	}
	// An access token is not a refresh token.
	if err := rotate("access_1", grant.ClientID, t0, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an access token used as a refresh token: %v, want ErrNotFound", err)
	}

	// The rightful app rotates.
	at := t0.Add(time.Hour)
	if err := rotate("refresh_1", grant.ClientID, at, "2"); err != nil {
		t.Fatalf("first rotation: %v", err)
	}
	if _, _, err := s.LookupAccessToken(ctx, "access_2", at); err != nil {
		t.Errorf("the new access token: %v", err)
	}

	// The old token again, exactly at the end of the grace period: accepted
	// as a retry of a request whose answer was lost.
	if err := rotate("refresh_1", grant.ClientID, at.Add(grace), "3"); err != nil {
		t.Errorf("retry within the grace period: %v", err)
	}

	// The old token again, one second later: this is what theft looks like.
	if err := rotate("refresh_1", grant.ClientID, at.Add(grace+time.Second), "4"); !errors.Is(err, ErrReused) {
		t.Errorf("reuse after the grace period: %v, want ErrReused", err)
	}
	// Everything issued under the grant is gone, including the newest pair.
	for _, hash := range []string{"access_2", "access_3"} {
		if _, _, err := s.LookupAccessToken(ctx, hash, at); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s after reuse was detected: %v, want ErrNotFound", hash, err)
		}
	}
	if err := rotate("refresh_3", grant.ClientID, at.Add(2*time.Minute), "5"); !errors.Is(err, ErrNotFound) {
		t.Errorf("newest refresh token after reuse was detected: %v, want ErrNotFound", err)
	}
}

func TestRefreshTokenExpires(t *testing.T) {
	s := openTestStore(t)
	_, grant, _ := signIn(t, s, "a")
	if err := s.SaveTokens(ctx, grant.ID, pair("1", t0)); err != nil {
		t.Fatal(err)
	}
	late := t0.Add(30 * 24 * time.Hour)
	if _, err := s.RotateRefreshToken(ctx, "refresh_1", grant.ClientID, late, time.Minute, pair("2", late)); !errors.Is(err, ErrExpired) {
		t.Errorf("at expiry: %v, want ErrExpired", err)
	}
}

func TestRevokeDeletesTheGrantAndReturnsTheAccount(t *testing.T) {
	s := openTestStore(t)
	accountA, grantA, _ := signIn(t, s, "a")
	_, grantB, _ := signIn(t, s, "b")
	for name, grant := range map[string]Grant{"a": grantA, "b": grantB} {
		if err := s.SaveTokens(ctx, grant.ID, pair(name, t0)); err != nil {
			t.Fatal(err)
		}
	}

	// Either token of the pair disconnects; here the access token is used.
	orphan, err := s.RevokeToken(ctx, "access_a")
	if err != nil {
		t.Fatal(err)
	}
	// The account comes back so that the caller can cancel the credentials
	// at the vendor; they are no longer in the database.
	if orphan == nil || orphan.ID != accountA.ID || orphan.Credentials != accountA.Credentials {
		t.Fatalf("RevokeToken returned %+v, want account %s", orphan, accountA.ID)
	}
	if _, err := s.GetAccount(ctx, accountA.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("account A after disconnect: %v, want ErrNotFound", err)
	}
	if _, err := s.RotateRefreshToken(ctx, "refresh_a", grantA.ClientID, t0, time.Minute, pair("x", t0)); !errors.Is(err, ErrNotFound) {
		t.Errorf("A's refresh token after disconnect: %v, want ErrNotFound", err)
	}

	// The other account is untouched.
	if _, _, err := s.LookupAccessToken(ctx, "access_b", t0); err != nil {
		t.Errorf("B's access token after A disconnected: %v", err)
	}
	if _, err := s.GetAccount(ctx, "acct_b"); err != nil {
		t.Errorf("account B after A disconnected: %v", err)
	}

	// Revoking something unknown succeeds and changes nothing.
	if orphan, err := s.RevokeToken(ctx, "no_such_token"); orphan != nil || err != nil {
		t.Errorf("revoking an unknown token: %+v, %v", orphan, err)
	}
}

func TestUpdateCredentials(t *testing.T) {
	s := openTestStore(t)
	account, _, _ := signIn(t, s, "a")
	if err := s.UpdateCredentials(ctx, account.ID, "v1.newer"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccount(ctx, account.ID)
	if err != nil || got.Credentials != "v1.newer" || got.VendorAccount != "owner-a" {
		t.Errorf("GetAccount = %+v, %v", got, err)
	}
	// An account that was disconnected meanwhile must not be brought back.
	if err := s.UpdateCredentials(ctx, "acct_gone", "v1.x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("updating a missing account: %v, want ErrNotFound", err)
	}
}

func TestConfirmationIsUsedOnce(t *testing.T) {
	s := openTestStore(t)
	expires := t0.Add(10 * time.Minute)

	if err := s.UseConfirmation(ctx, "cnf_1", expires); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if err := s.UseConfirmation(ctx, "cnf_1", expires); !errors.Is(err, ErrAlreadyUsed) {
		t.Errorf("second use: %v, want ErrAlreadyUsed", err)
	}
	if err := s.UseConfirmation(ctx, "cnf_2", expires); err != nil {
		t.Errorf("another confirmation: %v", err)
	}

	// Looking does not spend.
	for id, want := range map[string]bool{"cnf_1": true, "cnf_2": true, "cnf_3": false} {
		used, err := s.ConfirmationWasUsed(ctx, id)
		if err != nil || used != want {
			t.Errorf("ConfirmationWasUsed(%s) = %v, %v; want %v", id, used, err, want)
		}
	}
	if err := s.UseConfirmation(ctx, "cnf_3", expires); err != nil {
		t.Errorf("a confirmation that was only looked up could not be used: %v", err)
	}
}

func TestConfirmationRaceHasOneWinner(t *testing.T) {
	// Fifty requests arrive at the same moment with the same confirmation
	// token. However they interleave, exactly one may go on to write.
	s := openTestStore(t)
	const attempts = 50
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
		start   = make(chan struct{})
	)
	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := s.UseConfirmation(ctx, "cnf_race", t0.Add(10*time.Minute))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners++
			case !errors.Is(err, ErrAlreadyUsed):
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if winners != 1 {
		t.Errorf("%d of %d attempts were allowed, want exactly 1", winners, attempts)
	}
}

func TestSweep(t *testing.T) {
	s := openTestStore(t)

	// "old" signed in and then went away without disconnecting.
	oldAccount, oldGrant, _ := signIn(t, s, "old")
	if err := s.SaveTokens(ctx, oldGrant.ID, pair("old", t0)); err != nil {
		t.Fatal(err)
	}
	// "abandoned" opened the connect page, got a code and never came back.
	signIn(t, s, "abandoned")

	// Two registered apps, neither with a connection. One is stale.
	for id, created := range map[string]time.Time{"client_stale": t0, "client_recent": t0.Add(40 * 24 * time.Hour)} {
		if err := s.CreateClient(ctx, Client{ID: id, RedirectURIs: []string{"https://app.test/cb"}, CreatedAt: created}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UseConfirmation(ctx, "cnf_old", t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// A day later: only the abandoned sign-in has nothing left alive.
	orphans, err := s.Sweep(ctx, t0.Add(24*time.Hour), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0].ID != "acct_abandoned" {
		t.Errorf("after one day Sweep removed %+v, want only acct_abandoned", orphans)
	}
	// The confirmation record has expired, so its id may be recorded again
	// without clashing. (The token itself is long expired by then.)
	if err := s.UseConfirmation(ctx, "cnf_old", t0.Add(25*time.Hour)); err != nil {
		t.Errorf("expired confirmation record was not removed: %v", err)
	}

	// "current" connects on day 40 and is still in use.
	_, currentGrant, _ := signIn(t, s, "current")
	day41 := t0.Add(41 * 24 * time.Hour)
	if err := s.SaveTokens(ctx, currentGrant.ID, pair("current", day41)); err != nil {
		t.Fatal(err)
	}

	// Day 41: "old" has no live token left (refresh tokens last 30 days).
	orphans, err = s.Sweep(ctx, day41, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0].ID != oldAccount.ID || orphans[0].Credentials != oldAccount.Credentials {
		t.Errorf("on day 41 Sweep removed %+v, want only %s with its credentials", orphans, oldAccount.ID)
	}
	if _, err := s.GetAccount(ctx, "acct_current"); err != nil {
		t.Errorf("the account that is in use was removed: %v", err)
	}
	// Of the registrations without a connection, the one unused for more
	// than 30 days is gone and the recent one stays.
	if _, err := s.GetClient(ctx, "client_stale"); !errors.Is(err, ErrNotFound) {
		t.Errorf("stale registration: %v, want ErrNotFound", err)
	}
	if _, err := s.GetClient(ctx, "client_recent"); err != nil {
		t.Errorf("recent registration: %v", err)
	}
}

func TestSweepKeepsRegistrationsThatAreInUse(t *testing.T) {
	s := openTestStore(t)
	// An app registered long ago and has a live connection.
	if err := s.CreateClient(ctx, Client{ID: "client_a", RedirectURIs: []string{"https://app.test/cb"}, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	_, grant, _ := signIn(t, s, "a") // its grant names client_a
	later := t0.Add(200 * 24 * time.Hour)
	if err := s.SaveTokens(ctx, grant.ID, pair("a", later)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sweep(ctx, later, 90*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetClient(ctx, "client_a"); err != nil {
		t.Errorf("a registration with a live connection was removed: %v", err)
	}

	// TouchClient is what keeps an app that signs people in regularly from
	// looking unused.
	if err := s.CreateClient(ctx, Client{ID: "client_b", RedirectURIs: []string{"https://app.test/cb"}, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchClient(ctx, "client_b", later); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sweep(ctx, later.Add(24*time.Hour), 90*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetClient(ctx, "client_b"); err != nil {
		t.Errorf("a recently used registration was removed: %v", err)
	}
}

func TestRowsCannotPointAtNothing(t *testing.T) {
	// Foreign keys are off by default in SQLite. If the setting in Open were
	// lost, deleting a grant would leave its tokens behind and working.
	s := openTestStore(t)
	if err := s.SaveTokens(ctx, "grant_that_does_not_exist", pair("1", t0)); err == nil {
		t.Error("a token was saved for a grant that does not exist")
	}
}
