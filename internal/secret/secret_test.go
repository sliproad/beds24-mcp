package secret

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// testKeyring returns a keyring whose master key is the given byte repeated
// 32 times. Different bytes give unrelated keyrings.
func testKeyring(t *testing.T, fill byte) *Keyring {
	t.Helper()
	keys, err := NewKeyring(bytes.Repeat([]byte{fill}, KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestParseKey(t *testing.T) {
	raw := bytes.Repeat([]byte{0xfb}, KeySize) // 0xfb makes the two base64 alphabets differ

	// Every common way of writing the same 32 bytes is accepted, so the
	// output of `openssl rand -base64 32` can be pasted as it is.
	for name, text := range map[string]string{
		"standard, padded (what openssl prints)": base64.StdEncoding.EncodeToString(raw),
		"standard, no padding":                   base64.RawStdEncoding.EncodeToString(raw),
		"URL-safe, padded":                       base64.URLEncoding.EncodeToString(raw),
		"URL-safe, no padding":                   base64.RawURLEncoding.EncodeToString(raw),
		"with a trailing newline":                base64.StdEncoding.EncodeToString(raw) + "\n",
	} {
		key, err := ParseKey(text)
		if err != nil || !bytes.Equal(key, raw) {
			t.Errorf("%s: got %x, %v", name, key, err)
		}
	}

	// A key of the wrong size must be refused, not padded or cut: a short
	// key is a weak key.
	for name, text := range map[string]string{
		"empty":          "",
		"16 bytes":       base64.StdEncoding.EncodeToString(raw[:16]),
		"33 bytes":       base64.StdEncoding.EncodeToString(append(raw, 1)),
		"not base64":     "this is not a key!",
		"a 32-char word": strings.Repeat("k", 32), // decodes to 24 bytes
	} {
		if _, err := ParseKey(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewKeyringRejectsWrongSize(t *testing.T) {
	if _, err := NewKeyring(make([]byte, 16)); err == nil {
		t.Error("a 16-byte master key was accepted")
	}
}

func TestSealAndOpen(t *testing.T) {
	keys := testKeyring(t, 1)
	plaintext := []byte(`{"refreshToken":"invented-for-the-test"}`)
	bound := []byte("account-credentials:acct_1")

	sealed, err := keys.Seal(plaintext, bound)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "invented-for-the-test") {
		t.Fatal("the sealed value contains the plaintext")
	}

	opened, err := keys.Open(sealed, bound)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("Open = %q, %v", opened, err)
	}

	// Sealing the same value twice gives different results, so someone who
	// reads the database cannot tell that two accounts hold the same value.
	again, _ := keys.Seal(plaintext, bound)
	if again == sealed {
		t.Error("sealing the same value twice gave the same result (nonce reuse)")
	}

	// Everything below must fail, and fail the same way.
	//
	// The damaged copy has one character changed in the middle. (Not the
	// last one: in base64 the final character can carry unused bits, so
	// changing it does not always change the bytes it stands for.)
	middle := len(sealed) / 2
	damaged := sealed[:middle] + flip(sealed[middle]) + sealed[middle+1:]
	for name, attempt := range map[string]func() ([]byte, error){
		"bound to another account": func() ([]byte, error) { return keys.Open(sealed, []byte("account-credentials:acct_2")) },
		"another server's key":     func() ([]byte, error) { return testKeyring(t, 2).Open(sealed, bound) },
		"one character changed":    func() ([]byte, error) { return keys.Open(damaged, bound) },
		"cut short":                func() ([]byte, error) { return keys.Open(sealed[:20], bound) },
		"no version prefix":        func() ([]byte, error) { return keys.Open(strings.TrimPrefix(sealed, "v1."), bound) },
		"empty":                    func() ([]byte, error) { return keys.Open("", bound) },
		"not base64":               func() ([]byte, error) { return keys.Open("v1.!!!", bound) },
	} {
		if got, err := attempt(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Open = %q, %v; want ErrInvalid", name, got, err)
		}
	}
}

func TestTickets(t *testing.T) {
	keys := testKeyring(t, 1)
	payload := []byte(`{"client_id":"abc","exp":1800000000}`)

	ticket := keys.SignTicket("authorize-request", payload)
	got, err := keys.OpenTicket("authorize-request", ticket)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("OpenTicket = %q, %v", got, err)
	}

	// A ticket may travel through a URL or a form field unescaped.
	if strings.ContainsAny(ticket, "+/= \n") {
		t.Errorf("ticket contains characters that need escaping: %q", ticket)
	}

	// Swap in a different payload and keep the original signature: the most
	// direct forgery.
	_, signature, _ := strings.Cut(ticket, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"client_id":"evil","exp":1800000000}`)) + "." + signature

	for name, attempt := range map[string]func() ([]byte, error){
		// The property the confirmation tokens depend on: a ticket signed
		// for one purpose is worthless for another.
		"another purpose":           func() ([]byte, error) { return keys.OpenTicket("confirm-write", ticket) },
		"another server's key":      func() ([]byte, error) { return testKeyring(t, 2).OpenTicket("authorize-request", ticket) },
		"payload swapped":           func() ([]byte, error) { return keys.OpenTicket("authorize-request", forged) },
		"signature removed":         func() ([]byte, error) { return keys.OpenTicket("authorize-request", strings.Split(ticket, ".")[0]) },
		"signature emptied":         func() ([]byte, error) { return keys.OpenTicket("authorize-request", strings.Split(ticket, ".")[0]+".") },
		"empty":                     func() ([]byte, error) { return keys.OpenTicket("authorize-request", "") },
		"not base64":                func() ([]byte, error) { return keys.OpenTicket("authorize-request", "***.***") },
		"signature from a prefix":   func() ([]byte, error) { return keys.OpenTicket("authorize-request", ticket[:len(ticket)-4]) },
		"extra part appended":       func() ([]byte, error) { return keys.OpenTicket("authorize-request", ticket+".more") },
		"purposes are not a prefix": func() ([]byte, error) { return keys.OpenTicket("authorize-request-2", ticket) },
	} {
		if got, err := attempt(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: OpenTicket = %q, %v; want ErrInvalid", name, got, err)
		}
	}
}

func TestNewTokenAndID(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		token := NewToken()
		if len(token) != 43 { // 32 bytes in base64 without padding
			t.Fatalf("token has %d characters, want 43", len(token))
		}
		if seen[token] {
			t.Fatal("NewToken returned the same value twice")
		}
		seen[token] = true
	}
	id := NewID("acct_")
	if !strings.HasPrefix(id, "acct_") || len(id) != len("acct_")+24 {
		t.Errorf("NewID = %q", id)
	}
	if NewID("acct_") == id {
		t.Error("NewID returned the same value twice")
	}
}

func TestHash(t *testing.T) {
	// The published SHA-256 test vector for "abc". If this ever changes,
	// every stored token would stop matching.
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash("abc"); got != want {
		t.Errorf("Hash(abc) = %s", got)
	}
}

func TestEqual(t *testing.T) {
	if !Equal("same", "same") || Equal("same", "other") || Equal("same", "same ") || Equal("", "x") {
		t.Error("Equal gives a wrong answer")
	}
}

// flip returns a different character from the base64 URL alphabet.
func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}
