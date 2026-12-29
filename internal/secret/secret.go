// Package secret contains the small amount of cryptography this server needs.
//
// It has four jobs, each with one obvious function:
//
//   - Seal / Open: encrypt credentials before they are written to the
//     database, and decrypt them again (AES-256-GCM).
//   - SignTicket / OpenTicket: put a tamper-proof signature on short-lived
//     data that travels through a browser or through the AI model
//     (HMAC-SHA256).
//   - NewToken / NewID: make random values nobody can guess.
//   - Hash: turn a token into the value we store, so that a leaked database
//     does not contain usable tokens.
//
// Everything is derived from one 32-byte master key, which comes from the
// ENCRYPTION_KEY environment variable. Nothing here is home-made cryptography:
// every building block is from the Go standard library.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// KeySize is the length of the master key in bytes (256 bits).
const KeySize = 32

// sealedPrefix marks the format of an encrypted value. If the format or the
// key ever changes, a new prefix ("v2.") lets old and new values live side by
// side while they are re-encrypted.
const sealedPrefix = "v1."

// ErrInvalid is returned when a sealed value or a ticket cannot be trusted:
// it was cut short, changed, or made with a different key. The caller gets no
// more detail than that on purpose, because the reason is useful to an
// attacker and useless to an honest user.
var ErrInvalid = errors.New("secret: value is damaged or was not made by this server")

// ParseKey reads the master key from its text form.
//
// It accepts base64 in the standard or the URL-safe alphabet, with or without
// padding, so that `openssl rand -base64 32` works as it is.
func ParseKey(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("secret: the key is empty")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		key, err := enc.DecodeString(text)
		if err != nil {
			continue
		}
		if len(key) != KeySize {
			return nil, fmt.Errorf("secret: the key decodes to %d bytes, but %d are needed (create one with: openssl rand -base64 32)", len(key), KeySize)
		}
		return key, nil
	}
	return nil, errors.New("secret: the key is not valid base64 (create one with: openssl rand -base64 32)")
}

// Keyring holds the keys derived from the master key.
//
// One master key is turned into several independent keys, one per purpose
// ("key separation"). That way the key that encrypts the database can never
// be used to forge a signature, and a ticket signed for one purpose can never
// pass as a ticket for another.
type Keyring struct {
	master []byte
	aead   cipher.AEAD // AES-256-GCM, for data at rest

	mu       sync.Mutex
	signKeys map[string][]byte // purpose -> HMAC key, derived on first use
}

// NewKeyring derives the working keys from the 32-byte master key.
func NewKeyring(master []byte) (*Keyring, error) {
	if len(master) != KeySize {
		return nil, fmt.Errorf("secret: master key must be %d bytes, got %d", KeySize, len(master))
	}
	// HKDF (RFC 5869) is the standard way to derive keys from a key. The
	// "info" string names the purpose, so each purpose gets a different key.
	encryptionKey, err := hkdf.Key(sha256.New, master, nil, "sliproad/v1/encrypt-at-rest", KeySize)
	if err != nil {
		return nil, fmt.Errorf("secret: deriving the encryption key: %w", err)
	}
	block, err := aes.NewCipher(encryptionKey)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}
	// GCM is "authenticated encryption": Open fails if a single bit of the
	// ciphertext was changed, so tampering is detected, not just hidden.
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secret: %w", err)
	}
	return &Keyring{
		master:   append([]byte(nil), master...), // private copy
		aead:     aead,
		signKeys: make(map[string][]byte),
	}, nil
}

// Seal encrypts plaintext for storage.
//
// bound ("additional authenticated data") is not encrypted and not stored. It
// names the place the value belongs to, for example the account id. Open only
// succeeds when it is given the same bound value, so an encrypted credential
// copied from one account's row into another's will not decrypt.
func (k *Keyring) Seal(plaintext, bound []byte) (string, error) {
	// A nonce must never repeat for the same key. 96 random bits per value
	// is the standard choice for GCM.
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("secret: reading random bytes: %w", err)
	}
	// Seal appends the ciphertext to its first argument, so the stored value
	// is nonce followed by ciphertext.
	sealed := k.aead.Seal(nonce, nonce, plaintext, bound)
	return sealedPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Open decrypts a value made by Seal. It returns ErrInvalid if the value was
// changed, was made with another key, or is bound to something else.
func (k *Keyring) Open(sealed string, bound []byte) ([]byte, error) {
	body, ok := strings.CutPrefix(sealed, sealedPrefix)
	if !ok {
		return nil, ErrInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) < k.aead.NonceSize() {
		return nil, ErrInvalid
	}
	nonce, ciphertext := raw[:k.aead.NonceSize()], raw[k.aead.NonceSize():]
	plaintext, err := k.aead.Open(nil, nonce, ciphertext, bound)
	if err != nil {
		return nil, ErrInvalid
	}
	return plaintext, nil
}

// SignTicket returns payload with a signature attached, as text that is safe
// in a URL, a form field or a JSON string.
//
// A ticket is NOT encrypted: whoever holds it can read the payload. What they
// cannot do is change it, or make a new one. Use it for data that must come
// back to the server unchanged. Put an expiry time inside the payload and
// check it after OpenTicket.
//
// purpose separates kinds of tickets, for example "authorize-request" and
// "confirm-write". A ticket only opens with the purpose it was signed for.
func (k *Keyring) SignTicket(purpose string, payload []byte) string {
	mac := hmac.New(sha256.New, k.signKey(purpose))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// OpenTicket checks the signature on a ticket and returns its payload. It
// returns ErrInvalid for anything that was not signed by this server for this
// purpose.
func (k *Keyring) OpenTicket(purpose, ticket string) ([]byte, error) {
	payloadText, macText, ok := strings.Cut(ticket, ".")
	if !ok {
		return nil, ErrInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		return nil, ErrInvalid
	}
	got, err := base64.RawURLEncoding.DecodeString(macText)
	if err != nil {
		return nil, ErrInvalid
	}
	mac := hmac.New(sha256.New, k.signKey(purpose))
	mac.Write(payload)
	// hmac.Equal takes the same time whether the first or the last byte
	// differs, so the time a check takes tells an attacker nothing.
	if !hmac.Equal(got, mac.Sum(nil)) {
		return nil, ErrInvalid
	}
	return payload, nil
}

// signKey returns the HMAC key for one purpose, deriving it on first use.
func (k *Keyring) signKey(purpose string) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key, ok := k.signKeys[purpose]; ok {
		return key
	}
	key, err := hkdf.Key(sha256.New, k.master, nil, "sliproad/v1/sign/"+purpose, KeySize)
	if err != nil {
		// hkdf.Key only fails when asked for an absurdly long key, which
		// cannot happen with a constant 32. A panic here means a
		// programming error, not bad input.
		panic(fmt.Sprintf("secret: deriving signing key: %v", err))
	}
	k.signKeys[purpose] = key
	return key
}

// NewToken returns 256 random bits as 43 URL-safe characters. It is used for
// everything a client presents back to us as proof: authorization codes,
// access tokens and refresh tokens.
func NewToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing means the operating system cannot supply
		// randomness. Carrying on would produce guessable tokens.
		panic(fmt.Sprintf("secret: reading random bytes: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewID returns a random identifier with a readable prefix, for example
// "acct_9f2c4e…". Identifiers are not secrets, but they must not collide and
// must not be guessable in sequence.
func NewID(prefix string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("secret: reading random bytes: %v", err))
	}
	return prefix + hex.EncodeToString(b)
}

// Hash returns the SHA-256 of a token as hex. The database stores this value,
// never the token, so reading the database does not reveal a usable token.
//
// A plain hash is the right tool here because tokens are 256 random bits.
// Slow password hashes (bcrypt, argon2) exist to protect short, guessable
// secrets, and would only cost time on every request.
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Equal compares two strings in constant time. Use it wherever a secret
// value from a request is compared with the expected value.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
