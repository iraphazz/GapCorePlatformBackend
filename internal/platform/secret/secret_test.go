package secret

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func box(t *testing.T, fill byte) *Box {
	t.Helper()
	b, err := New(bytes.Repeat([]byte{fill}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealOpen(t *testing.T) {
	b := box(t, 1)
	plain := "EAAG-token-da-meta-123"
	s := b.Seal(plain)
	if !IsSealed(s) || strings.Contains(s, plain) {
		t.Fatalf("sealed: %q", s)
	}
	if s2 := b.Seal(plain); s2 == s {
		t.Fatal("each seal uses a fresh nonce")
	}
	if b.Seal(s) != s {
		t.Fatal("sealing twice must not wrap again")
	}
	if got, err := b.Open(s); err != nil || got != plain {
		t.Fatalf("open: %q %v", got, err)
	}
	if b.Seal("") != "" {
		t.Fatal("empty stays empty")
	}
}

func TestPlainTextPassesThrough(t *testing.T) {
	b := box(t, 1)
	if got, err := b.Open("texto antigo"); err != nil || got != "texto antigo" {
		t.Fatalf("legacy: %q %v", got, err)
	}
	var none *Box
	if none.Seal("x") != "x" {
		t.Fatal("no key: plain text")
	}
	if _, err := none.Open(b.Seal("x")); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("no key can't open a sealed value: %v", err)
	}
}

func TestWrongKeyOrTampered(t *testing.T) {
	s := box(t, 1).Seal("segredo")
	if _, err := box(t, 2).Open(s); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("wrong key: %v", err)
	}
	tampered := s[:len(s)-2] + "AA"
	if _, err := box(t, 1).Open(tampered); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := box(t, 1).Open(prefix + "!!"); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestParseKey(t *testing.T) {
	good := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if k, err := ParseKey(" " + good + "\n"); err != nil || len(k) != 32 {
		t.Fatalf("good: %v", err)
	}
	for _, bad := range []string{"", "curta", base64.StdEncoding.EncodeToString([]byte("16 bytes apenas!"))} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}
