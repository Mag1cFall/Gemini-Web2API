package chromeauth

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"testing"
)

func encryptTestV10(t *testing.T, key []byte, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	pad := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	iv := bytes.Repeat([]byte(" "), aes.BlockSize)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return append([]byte("v10"), out...)
}

func encryptTestV20(t *testing.T, key []byte, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := []byte("0123456789ab")
	sealed := gcm.Seal(nil, nonce, plaintext, nil)
	out := append([]byte("v20"), nonce...)
	return append(out, sealed...)
}

func TestDecryptToken(t *testing.T) {
	v10Key := []byte("0123456789abcdef")
	v20Key := []byte("0123456789abcdef0123456789abcdef")
	want := "1//0gTEST_REFRESH_TOKEN"

	t.Run("v10 valid", func(t *testing.T) {
		got, err := decryptToken(v10Key, encryptTestV10(t, v10Key, []byte(want)))
		if err != nil {
			t.Fatalf("decryptToken(v10): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("v20 valid", func(t *testing.T) {
		got, err := decryptToken(v20Key, encryptTestV20(t, v20Key, []byte(want)))
		if err != nil {
			t.Fatalf("decryptToken(v20): %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("invalid inputs", func(t *testing.T) {
		cases := []struct {
			name string
			key  []byte
			data []byte
		}{
			{"empty", v10Key, nil},
			{"unknown prefix", v10Key, []byte("v99abcdefghijklm")},
			{"truncated v10", v10Key, []byte("v10short")},
			{"unaligned v10", v10Key, append([]byte("v10"), make([]byte, 17)...)},
			{"wrong key v10", []byte("fedcba9876543210"), encryptTestV10(t, v10Key, []byte(want))},
		}
		for _, tc := range cases {
			if _, err := decryptToken(tc.key, tc.data); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		}
	})
}
