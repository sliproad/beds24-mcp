// Package store is the server's memory: registered apps, connected accounts,
// and the codes and tokens issued for them. It is a thin, explicit layer over
// one SQLite file.
//
// Why SQLite: the demo runs as a single small machine, and a database that is
// just a file on a disk has nothing else to deploy, secure or pay for. Every
// operation below is one short transaction, so moving to PostgreSQL later
// means rewriting this one package and nothing else.
//
// The package knows nothing about OAuth or about Beds24. It stores what it is
// given and enforces three rules that are easier to get right in one place:
// codes work once, refresh tokens rotate, and confirmations work once.
package store

import (
	"context"
	"database/sql"
	_ "embed" // for the schema file below
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver; pure Go, so no C compiler is needed
)

//go:embed schema.sql
var schema string

// Errors the callers are expected to tell apart.
var (
	// ErrNotFound means there is no such row. For a token or a code this is
	// the normal answer for anything unknown, forged or already deleted.
	ErrNotFound = errors.New("store: not found")
	// ErrExpired means the row existed but its time has run out.
	ErrExpired = errors.New("store: expired")
	// ErrReused means a one-time value was presented a second time. This is
	// what theft looks like, so the whole grant has been deleted.
	ErrReused = errors.New("store: one-time value was used twice; the grant has been revoked")
	// ErrAlreadyUsed means a confirmation token was spent before.
	ErrAlreadyUsed = errors.New("store: confirmation was already used")
)

// Client is an app that registered itself (see the clients table).
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
	CreatedAt    time.Time
}

// Account is one connected vendor account. Credentials is the encrypted form;
// this package never sees the plain value.
type Account struct {
	ID            string
	VendorAccount string
	Credentials   string
	CreatedAt     time.Time
}

// Grant is one person's approval of one app for one account.
type Grant struct {
	ID         string
	AccountID  string
	ClientID   string
	ClientName string
	Scopes     []string
	Resource   string
	CreatedAt  time.Time
}

// AuthCode is a one-time authorization code, identified by its hash.
type AuthCode struct {
	Hash          string
	GrantID       string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	ExpiresAt     time.Time
}

// TokenPair is the hashes and expiry times of a new access and refresh token.
type TokenPair struct {
	AccessHash     string
	AccessExpires  time.Time
	RefreshHash    string
	RefreshExpires time.Time
}

// Store is a handle on the database. It is safe for use by many goroutines.
type Store struct {
	db *sql.DB
}

// Open opens the database file at path, creating the file, its folder and the
// tables if they do not exist yet.
func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: resolving %q: %w", path, err)
	}
	// 0700: only the server's own user may enter the folder. SQLite keeps
	// two helper files next to the database, and this covers all three.
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("store: creating the data folder: %w", err)
	}
	// The file holds encrypted credentials and token hashes; nobody but the
	// server's user needs to read it. It is created here, before SQLite
	// touches it, for two reasons: the file never exists with wider
	// permissions, not even for a moment, and SQLite gives its two helper
	// files (-wal and -shm) the same permissions as the database file. An
	// empty file is a valid, empty SQLite database.
	file, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: creating %s: %w", abs, err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("store: creating %s: %w", abs, err)
	}
	// For a file that existed already, perhaps with wider permissions.
	if err := os.Chmod(abs, 0o600); err != nil {
		return nil, fmt.Errorf("store: restricting access to %s: %w", abs, err)
	}

	// The settings SQLite calls "pragmas" are passed in the connection
	// string so they apply to every connection:
	//   busy_timeout  wait up to 5 s for a lock instead of failing at once
	//   journal_mode  WAL: readers do not block the writer, and a crash
	//                 cannot leave a half-written database
	//   synchronous   NORMAL is the recommended, safe setting with WAL
	//   foreign_keys  make ON DELETE CASCADE in the schema actually work
	// _txlock=immediate takes the write lock when a transaction starts, so
	// two transactions cannot both read and then deadlock on writing.
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	query.Add("_pragma", "foreign_keys(ON)")
	query.Set("_txlock", "immediate")
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: query.Encode()}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: opening %s: %w", abs, err)
	}
	// SQLite allows one writer at a time. Using a single connection makes
	// that explicit and removes a whole class of "database is locked"
	// errors. Every query here takes well under a millisecond, so one
	// connection is plenty for this workload.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: creating tables: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases the database file.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether the database answers. The health check uses it.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// CredentialsBinding is the value that an account's encrypted credentials are
// bound to (see secret.Keyring.Seal). Encrypting and decrypting must use the
// same value, so it is defined once, here.
func CredentialsBinding(accountID string) []byte {
	return []byte("account-credentials:" + accountID)
}

// ---------------------------------------------------------------------------
// Registered apps (Dynamic Client Registration)
// ---------------------------------------------------------------------------

// CreateClient saves a newly registered app.
func (s *Store) CreateClient(ctx context.Context, c Client) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return fmt.Errorf("store: encoding redirect URIs: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO clients (client_id, client_name, redirect_uris, created_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?)`,
		c.ID, c.Name, string(uris), c.CreatedAt.Unix(), c.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("store: saving client: %w", err)
	}
	return nil
}

// GetClient returns a registered app, or ErrNotFound.
func (s *Store) GetClient(ctx context.Context, clientID string) (Client, error) {
	var (
		c       Client
		uris    string
		created int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, client_name, redirect_uris, created_at FROM clients WHERE client_id = ?`,
		clientID).Scan(&c.ID, &c.Name, &uris, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Client{}, ErrNotFound
	}
	if err != nil {
		return Client{}, fmt.Errorf("store: reading client: %w", err)
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return Client{}, fmt.Errorf("store: decoding redirect URIs: %w", err)
	}
	c.CreatedAt = time.Unix(created, 0).UTC()
	return c, nil
}

// TouchClient records that an app was just used, so that Sweep only removes
// registrations nobody uses any more.
func (s *Store) TouchClient(ctx context.Context, clientID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE clients SET last_used_at = ? WHERE client_id = ?`, now.Unix(), clientID)
	if err != nil {
		return fmt.Errorf("store: updating client: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Signing in: account + grant + authorization code
// ---------------------------------------------------------------------------

// CreateSignIn saves the result of a completed connect page: the account, the
// grant and the authorization code. The three rows are written in one
// transaction, so a crash can never leave a code that points at nothing.
func (s *Store) CreateSignIn(ctx context.Context, a Account, g Grant, c AuthCode) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO accounts (account_id, vendor_account, credentials, created_at) VALUES (?, ?, ?, ?)`,
			a.ID, a.VendorAccount, a.Credentials, a.CreatedAt.Unix()); err != nil {
			return fmt.Errorf("saving account: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO grants (grant_id, account_id, client_id, client_name, scope, resource, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			g.ID, g.AccountID, g.ClientID, g.ClientName, strings.Join(g.Scopes, " "), g.Resource, g.CreatedAt.Unix()); err != nil {
			return fmt.Errorf("saving grant: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO auth_codes (code_hash, grant_id, client_id, redirect_uri, code_challenge, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			c.Hash, c.GrantID, c.ClientID, c.RedirectURI, c.CodeChallenge, c.ExpiresAt.Unix()); err != nil {
			return fmt.Errorf("saving authorization code: %w", err)
		}
		return nil
	})
}

// RedeemAuthCode marks an authorization code as used and returns it with its
// grant. A code works exactly once:
//
//   - unknown code           -> ErrNotFound
//   - expired code           -> ErrExpired
//   - code used before       -> ErrReused, and the grant is deleted, which
//     also deletes every token that the first use produced
//
// The last rule comes from OAuth 2.1: a second use means the code leaked, and
// we cannot tell which of the two callers is the real app.
func (s *Store) RedeemAuthCode(ctx context.Context, codeHash string, now time.Time) (AuthCode, Grant, error) {
	var (
		code   AuthCode
		grant  Grant
		result error // the answer for the caller; nil means "redeemed"
	)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var (
			expires int64
			usedAt  sql.NullInt64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT code_hash, grant_id, client_id, redirect_uri, code_challenge, expires_at, used_at
			 FROM auth_codes WHERE code_hash = ?`, codeHash).
			Scan(&code.Hash, &code.GrantID, &code.ClientID, &code.RedirectURI, &code.CodeChallenge, &expires, &usedAt)
		if errors.Is(err, sql.ErrNoRows) {
			result = ErrNotFound
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading authorization code: %w", err)
		}
		code.ExpiresAt = time.Unix(expires, 0).UTC()

		if usedAt.Valid {
			// Second use. Deleting the grant cascades to its codes and tokens.
			// This must be committed, so the transaction returns nil and the
			// verdict travels in result.
			if _, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE grant_id = ?`, code.GrantID); err != nil {
				return fmt.Errorf("revoking grant after code reuse: %w", err)
			}
			result = ErrReused
			return nil
		}
		if !now.Before(code.ExpiresAt) {
			result = ErrExpired
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE auth_codes SET used_at = ? WHERE code_hash = ?`, now.Unix(), codeHash); err != nil {
			return fmt.Errorf("marking authorization code as used: %w", err)
		}
		grant, err = grantByID(ctx, tx, code.GrantID)
		return err
	})
	if err != nil {
		return AuthCode{}, Grant{}, err
	}
	if result != nil {
		return AuthCode{}, Grant{}, result
	}
	return code, grant, nil
}

// ---------------------------------------------------------------------------
// Tokens
// ---------------------------------------------------------------------------

// SaveTokens stores a new access and refresh token for a grant.
func (s *Store) SaveTokens(ctx context.Context, grantID string, p TokenPair) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		return insertTokens(ctx, tx, grantID, p)
	})
}

// LookupAccessToken returns the grant an access token belongs to, and when
// the token expires. It returns ErrNotFound for anything that is not a live
// access token, including refresh tokens: a refresh token must never be
// accepted as proof on the MCP endpoint.
func (s *Store) LookupAccessToken(ctx context.Context, tokenHash string, now time.Time) (Grant, time.Time, error) {
	var (
		g       Grant
		scope   string
		created int64
		expires int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT g.grant_id, g.account_id, g.client_id, g.client_name, g.scope, g.resource, g.created_at, t.expires_at
		 FROM tokens t JOIN grants g ON g.grant_id = t.grant_id
		 WHERE t.token_hash = ? AND t.kind = 'access'`, tokenHash).
		Scan(&g.ID, &g.AccountID, &g.ClientID, &g.ClientName, &scope, &g.Resource, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, time.Time{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, time.Time{}, fmt.Errorf("store: reading access token: %w", err)
	}
	expiresAt := time.Unix(expires, 0).UTC()
	if !now.Before(expiresAt) {
		return Grant{}, time.Time{}, ErrExpired
	}
	g.Scopes = strings.Fields(scope)
	g.CreatedAt = time.Unix(created, 0).UTC()
	return g, expiresAt, nil
}

// RotateRefreshToken swaps a refresh token for a new token pair.
//
// Each refresh token is meant to be used once ("rotation"). If a stolen
// refresh token is used, either the thief or the real app will present an
// already-rotated token, and we notice:
//
//   - unknown token                       -> ErrNotFound
//   - expired token                       -> ErrExpired
//   - rotated more than `grace` ago       -> ErrReused, and the grant is deleted
//   - rotated less than `grace` ago       -> accepted: a new pair is issued
//
// The last case exists because networks fail. If our answer to a refresh is
// lost on the way, the app has no new token and can only try again with the
// old one. Without a short grace period that honest retry would look like
// theft and disconnect the user.
//
// clientID is the app presenting the token. A refresh token only works for
// the app it was issued to; for any other it is treated as unknown.
func (s *Store) RotateRefreshToken(ctx context.Context, oldHash, clientID string, now time.Time, grace time.Duration, next TokenPair) (Grant, error) {
	var (
		grant  Grant
		result error
	)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var (
			grantID string
			expires int64
			rotated sql.NullInt64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT grant_id, expires_at, rotated_at FROM tokens WHERE token_hash = ? AND kind = 'refresh'`,
			oldHash).Scan(&grantID, &expires, &rotated)
		if errors.Is(err, sql.ErrNoRows) {
			result = ErrNotFound
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading refresh token: %w", err)
		}
		grant, err = grantByID(ctx, tx, grantID)
		if err != nil {
			return err
		}
		if grant.ClientID != clientID {
			result = ErrNotFound
			return nil
		}
		if !now.Before(time.Unix(expires, 0)) {
			result = ErrExpired
			return nil
		}
		if rotated.Valid {
			if now.Sub(time.Unix(rotated.Int64, 0)) > grace {
				if _, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE grant_id = ?`, grantID); err != nil {
					return fmt.Errorf("revoking grant after refresh token reuse: %w", err)
				}
				result = ErrReused
				return nil
			}
			// Within the grace period: treat as a retry and fall through.
		} else {
			// The old row is kept (not deleted) so that a later reuse can
			// still be recognised. Sweep removes it when it expires.
			if _, err := tx.ExecContext(ctx,
				`UPDATE tokens SET rotated_at = ? WHERE token_hash = ?`, now.Unix(), oldHash); err != nil {
				return fmt.Errorf("marking refresh token as rotated: %w", err)
			}
		}
		return insertTokens(ctx, tx, grantID, next)
	})
	if err != nil {
		return Grant{}, err
	}
	if result != nil {
		return Grant{}, result
	}
	return grant, nil
}

// RevokeToken deletes the grant that a token (access or refresh) belongs to,
// and with it every other token of that grant. This is "disconnect".
//
// If the account has no grant left afterwards, the account row is deleted too
// and returned, so the caller can tell the vendor to cancel the credentials.
// An unknown token is not an error: the result is the same as success.
func (s *Store) RevokeToken(ctx context.Context, tokenHash string) (orphan *Account, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var grantID, accountID string
		err := tx.QueryRowContext(ctx,
			`SELECT g.grant_id, g.account_id FROM tokens t JOIN grants g ON g.grant_id = t.grant_id
			 WHERE t.token_hash = ?`, tokenHash).Scan(&grantID, &accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading token: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE grant_id = ?`, grantID); err != nil {
			return fmt.Errorf("deleting grant: %w", err)
		}
		orphans, err := deleteAccountsWithoutGrants(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if len(orphans) > 0 {
			orphan = &orphans[0]
		}
		return nil
	})
	return orphan, err
}

// ---------------------------------------------------------------------------
// Accounts
// ---------------------------------------------------------------------------

// GetAccount returns a connected account, or ErrNotFound.
func (s *Store) GetAccount(ctx context.Context, accountID string) (Account, error) {
	var (
		a       Account
		created int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT account_id, vendor_account, credentials, created_at FROM accounts WHERE account_id = ?`,
		accountID).Scan(&a.ID, &a.VendorAccount, &a.Credentials, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, fmt.Errorf("store: reading account: %w", err)
	}
	a.CreatedAt = time.Unix(created, 0).UTC()
	return a, nil
}

// UpdateCredentials replaces the encrypted credentials of an account. It is
// used when the vendor hands us a fresh access token to keep.
func (s *Store) UpdateCredentials(ctx context.Context, accountID, sealed string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET credentials = ? WHERE account_id = ?`, sealed, accountID)
	if err != nil {
		return fmt.Errorf("store: updating credentials: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Confirmations (the preview -> commit step of write tools)
// ---------------------------------------------------------------------------

// UseConfirmation records that a confirmation token was spent. It returns
// ErrAlreadyUsed if the same id was recorded before, which is how a
// confirmation is limited to a single use.
func (s *Store) UseConfirmation(ctx context.Context, confirmationID string, expiresAt time.Time) error {
	// INSERT OR IGNORE does nothing when the id already exists, and the
	// number of affected rows tells us which case we are in. Doing this in
	// one statement means two requests racing with the same token cannot
	// both win.
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO used_confirmations (confirmation_id, expires_at) VALUES (?, ?)`,
		confirmationID, expiresAt.Unix())
	if err != nil {
		return fmt.Errorf("store: recording confirmation: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAlreadyUsed
	}
	return nil
}

// ConfirmationWasUsed reports whether a confirmation token has been spent.
// It only looks; UseConfirmation is the call that decides who may write.
func (s *Store) ConfirmationWasUsed(ctx context.Context, confirmationID string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM used_confirmations WHERE confirmation_id = ?`, confirmationID).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("store: looking up confirmation: %w", err)
	}
	return found > 0, nil
}

// ---------------------------------------------------------------------------
// Housekeeping
// ---------------------------------------------------------------------------

// Sweep deletes everything that has expired. It returns the accounts that
// were removed because no grant refers to them any more, so the caller can
// ask the vendor to cancel their credentials.
//
// This is what keeps the promise "credentials are deleted when you
// disconnect" true even when an app goes away without telling us: once its
// last token has expired, the account goes too.
func (s *Store) Sweep(ctx context.Context, now time.Time, unusedClientAge time.Duration) ([]Account, error) {
	var orphans []Account
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		t := now.Unix()
		steps := []struct {
			what string
			sql  string
			args []any
		}{
			{"authorization codes", `DELETE FROM auth_codes WHERE expires_at <= ?`, []any{t}},
			{"tokens", `DELETE FROM tokens WHERE expires_at <= ?`, []any{t}},
			{"confirmations", `DELETE FROM used_confirmations WHERE expires_at <= ?`, []any{t}},
			// A grant with no code and no token left can never be used again.
			{"dead grants", `DELETE FROM grants
				WHERE grant_id NOT IN (SELECT grant_id FROM tokens)
				  AND grant_id NOT IN (SELECT grant_id FROM auth_codes)`, nil},
			// Registrations pile up, because some apps register again on every
			// new connection. Remove the ones nobody has used for a long time.
			{"unused clients", `DELETE FROM clients
				WHERE last_used_at <= ? AND client_id NOT IN (SELECT client_id FROM grants)`,
				[]any{now.Add(-unusedClientAge).Unix()}},
		}
		for _, step := range steps {
			if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
				return fmt.Errorf("deleting expired %s: %w", step.what, err)
			}
		}
		var err error
		orphans, err = deleteAccountsWithoutGrants(ctx, tx, "")
		return err
	})
	return orphans, err
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// inTx runs fn inside a transaction: either everything fn did is saved, or
// nothing is.
func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: starting transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: saving changes: %w", err)
	}
	return nil
}

func insertTokens(ctx context.Context, tx *sql.Tx, grantID string, p TokenPair) error {
	const insert = `INSERT INTO tokens (token_hash, kind, grant_id, expires_at) VALUES (?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, insert, p.AccessHash, "access", grantID, p.AccessExpires.Unix()); err != nil {
		return fmt.Errorf("saving access token: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insert, p.RefreshHash, "refresh", grantID, p.RefreshExpires.Unix()); err != nil {
		return fmt.Errorf("saving refresh token: %w", err)
	}
	return nil
}

func grantByID(ctx context.Context, tx *sql.Tx, grantID string) (Grant, error) {
	var (
		g       Grant
		scope   string
		created int64
	)
	err := tx.QueryRowContext(ctx,
		`SELECT grant_id, account_id, client_id, client_name, scope, resource, created_at
		 FROM grants WHERE grant_id = ?`, grantID).
		Scan(&g.ID, &g.AccountID, &g.ClientID, &g.ClientName, &scope, &g.Resource, &created)
	if err != nil {
		return Grant{}, fmt.Errorf("reading grant: %w", err)
	}
	g.Scopes = strings.Fields(scope)
	g.CreatedAt = time.Unix(created, 0).UTC()
	return g, nil
}

// deleteAccountsWithoutGrants removes accounts that no grant refers to and
// returns them. With onlyAccountID set it looks at that one account; with an
// empty string it looks at all of them.
func deleteAccountsWithoutGrants(ctx context.Context, tx *sql.Tx, onlyAccountID string) ([]Account, error) {
	query := `SELECT account_id, vendor_account, credentials, created_at FROM accounts
	          WHERE account_id NOT IN (SELECT account_id FROM grants)`
	var args []any
	if onlyAccountID != "" {
		query += ` AND account_id = ?`
		args = append(args, onlyAccountID)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("finding accounts without grants: %w", err)
	}
	var orphans []Account
	for rows.Next() {
		var (
			a       Account
			created int64
		)
		if err := rows.Scan(&a.ID, &a.VendorAccount, &a.Credentials, &created); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading account: %w", err)
		}
		a.CreatedAt = time.Unix(created, 0).UTC()
		orphans = append(orphans, a)
	}
	// The rows must be fully read and closed before the same (single)
	// connection can run the DELETE statements below.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("reading accounts: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading accounts: %w", err)
	}
	for _, a := range orphans {
		if _, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE account_id = ?`, a.ID); err != nil {
			return nil, fmt.Errorf("deleting account: %w", err)
		}
	}
	return orphans, nil
}
