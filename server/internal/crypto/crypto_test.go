package crypto

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// keyFromEnv is the shape every caller uses: derive once from the environment.
func keyFromEnv(t *testing.T) []byte {
	t.Helper()
	t.Setenv(envKey, "test-secret-key-0123456789")
	key, err := Key()
	if err != nil {
		t.Fatalf("Key() error = %v", err)
	}
	return key
}

func TestKeyRequiresEnv(t *testing.T) {
	t.Setenv(envKey, "")
	if _, err := Key(); !errors.Is(err, errMissingKey) {
		t.Fatalf("Key() with no env = %v, want errMissingKey", err)
	}
	if _, err := Key(); err == nil {
		t.Fatal("Key() with no env returned nil error")
	}
}

func TestKeyRejectsShortMaterial(t *testing.T) {
	t.Setenv(envKey, "0123456789abcde") // 15 bytes
	if _, err := Key(); !errors.Is(err, errShortKey) {
		t.Fatalf("Key() with 15 bytes = %v, want errShortKey", err)
	}
	t.Setenv(envKey, "0123456789abcdef") // 16 bytes, the boundary
	if _, err := Key(); err != nil {
		t.Fatalf("Key() with 16 bytes = %v, want nil", err)
	}
}

func TestKeyIsStableAnd32Bytes(t *testing.T) {
	key := keyFromEnv(t)
	if len(key) != 32 {
		t.Fatalf("Key() length = %d, want 32", len(key))
	}
	again, err := Key()
	if err != nil {
		t.Fatalf("Key() second call = %v", err)
	}
	if !bytes.Equal(key, again) {
		t.Fatal("Key() is not stable across calls; stored credentials could never be decrypted")
	}
	// A different secret must derive a different key.
	t.Setenv(envKey, "test-secret-key-9876543210")
	other, err := Key()
	if err != nil {
		t.Fatalf("Key() other = %v", err)
	}
	if bytes.Equal(key, other) {
		t.Fatal("two different secrets derived the same key")
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := keyFromEnv(t)
	cases := map[string][]byte{
		"empty":        {},
		"short":        []byte("x"),
		"json":         []byte(`{"bot_token":"123:abc","chat_id":"-100"}`),
		"binary":       {0x00, 0xff, 0x10, 0x00, 0x7f},
		"long":         bytes.Repeat([]byte("secret-material "), 4096),
		"unicode":      []byte("chave secreta 🔐"),
		"newlines":     []byte("line one\nline two\r\n"),
		"nul-inside":   []byte("before\x00after"),
		"invalid-utf8": {0xc3, 0x28, 0xa0, 0xa1},
	}
	for name, plaintext := range cases {
		t.Run(name, func(t *testing.T) {
			encoded, err := Encrypt(key, plaintext)
			if err != nil {
				t.Fatalf("Encrypt() error = %v", err)
			}
			if encoded == "" {
				t.Fatal("Encrypt() returned an empty string")
			}
			if len(plaintext) >= 8 {
				raw, decodeErr := base64.StdEncoding.DecodeString(encoded)
				if decodeErr != nil {
					t.Fatalf("decode: %v", decodeErr)
				}
				if bytes.Contains(raw, plaintext) {
					t.Fatal("ciphertext contains the plaintext")
				}
			}
			decoded, err := Decrypt(key, encoded)
			if err != nil {
				t.Fatalf("Decrypt() error = %v", err)
			}
			if !bytes.Equal(decoded, plaintext) {
				t.Fatalf("round trip = %q, want %q", decoded, plaintext)
			}
		})
	}
}

func TestEncryptUsesAFreshNonce(t *testing.T) {
	key := keyFromEnv(t)
	first, err := Encrypt(key, []byte("same input"))
	if err != nil {
		t.Fatalf("Encrypt() error = %v", err)
	}
	for i := 0; i < 32; i++ {
		next, err := Encrypt(key, []byte("same input"))
		if err != nil {
			t.Fatalf("Encrypt() error = %v", err)
		}
		if next == first {
			t.Fatal("two encryptions of the same plaintext are identical: the nonce is not fresh")
		}
	}
}

func TestDecryptRejectsTampering(t *testing.T) {
	key := keyFromEnv(t)
	encoded, err := Encrypt(key, []byte("integrity matters"))
	if err != nil {
		t.Fatalf("Encrypt() error = %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, offset := range []int{0, 1, len(raw) / 2, len(raw) - 1} {
		tampered := append([]byte(nil), raw...)
		tampered[offset] ^= 0x01
		_, err := Decrypt(key, base64.StdEncoding.EncodeToString(tampered))
		if !errors.Is(err, ErrDecrypt) {
			t.Fatalf("tampered byte %d: error = %v, want ErrDecrypt", offset, err)
		}
	}
}

func TestDecryptRejectsWrongKey(t *testing.T) {
	key := keyFromEnv(t)
	encoded, err := Encrypt(key, []byte("bound to one key"))
	if err != nil {
		t.Fatalf("Encrypt() error = %v", err)
	}
	t.Setenv(envKey, "another-secret-key-0123456789")
	other, err := Key()
	if err != nil {
		t.Fatalf("Key() error = %v", err)
	}
	if _, err := Decrypt(other, encoded); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("Decrypt() with a different key = %v, want ErrDecrypt", err)
	}
}

func TestDecryptRejectsMalformedInput(t *testing.T) {
	key := keyFromEnv(t)
	// Anything shorter than a nonce can never be a valid ciphertext.
	for _, encoded := range []string{
		"",
		"!!!!not base64!!!!",
		base64.StdEncoding.EncodeToString([]byte("short")),
		base64.StdEncoding.EncodeToString(make([]byte, 11)),
	} {
		if _, err := Decrypt(key, encoded); !errors.Is(err, ErrDecrypt) && !strings.Contains(err.Error(), "decode") {
			t.Fatalf("Decrypt(%q) = %v, want ErrDecrypt or a decode error", encoded, err)
		}
	}
}

func TestEmptyKeyIsRefused(t *testing.T) {
	if _, err := Encrypt(nil, []byte("data")); !errors.Is(err, errMissingKey) {
		t.Fatalf("Encrypt() with no key = %v, want errMissingKey", err)
	}
	if _, err := Decrypt(nil, "anything"); !errors.Is(err, errMissingKey) {
		t.Fatalf("Decrypt() with no key = %v, want errMissingKey", err)
	}
}

func TestMustKeyPanicsWithoutEnv(t *testing.T) {
	t.Setenv(envKey, "")
	defer func() {
		if recover() == nil {
			t.Fatal("MustKey() did not panic without a key")
		}
	}()
	_ = MustKey()
}
