package crypt_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/AlexGalhardo/vukem/crypt"
)

func randomKey(t *testing.T) []byte {
	t.Helper()

	k := make([]byte, crypt.KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	return k
}

func TestSealAndOpenJSONEnvelope(t *testing.T) {
	t.Parallel()

	oldKey := randomKey(t)
	newKey := randomKey(t)

	encOld, err := crypt.New(oldKey)
	if err != nil {
		t.Fatalf("crypt.New(old): %v", err)
	}

	encNew, err := crypt.New(newKey, oldKey)
	if err != nil {
		t.Fatalf("crypt.New(new, old): %v", err)
	}

	ad := []byte("api_requests.config_json:user-1:req-1")
	plain := json.RawMessage(`{"auth":{"type":"bearer","token":"secret-value"}}`)

	sealed, err := encOld.SealJSON(plain, ad)
	if err != nil {
		t.Fatalf("SealJSON: %v", err)
	}

	if !crypt.IsSealedJSON(sealed) {
		t.Fatalf("IsSealedJSON(%s) = false, want true", sealed)
	}

	if strings.Contains(string(sealed), "secret-value") {
		t.Fatalf("plaintext leaked in sealed envelope: %s", sealed)
	}

	// Opens cleanly under rotated encrypter with matching AD.
	got, wasSealed, err := encNew.OpenJSON(sealed, ad)
	if err != nil {
		t.Fatalf("OpenJSON(rotated): %v", err)
	}

	if !wasSealed || string(got) != string(plain) {
		t.Fatalf("OpenJSON = (%s, %v), want (%s, true)", got, wasSealed, plain)
	}

	// Wrong AD fails with ErrInvalid.
	_, wrongADSealed, wrongADErr := encNew.OpenJSON(sealed, []byte("other-row"))
	if !wrongADSealed || !errors.Is(wrongADErr, crypt.ErrInvalid) {
		t.Fatalf("OpenJSON(wrong AD) = (sealed=%v, err=%v), want (true, ErrInvalid)", wrongADSealed, wrongADErr)
	}

	// Plaintext JSON passes through untouched (rolling upgrade / non-secret row).
	unsealed := json.RawMessage(`{"mode":"fast"}`)
	if crypt.IsSealedJSON(unsealed) {
		t.Fatal("IsSealedJSON(unsealed) = true, want false")
	}

	gotPlain, wasSealed, err := encNew.OpenJSON(unsealed, ad)
	if err != nil || wasSealed || string(gotPlain) != string(unsealed) {
		t.Fatalf("OpenJSON(unsealed) = (%s, %v, %v), want (%s, false, nil)", gotPlain, wasSealed, err, unsealed)
	}

	// Non-object JSON or empty input passes through as unsealed.
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`""`), json.RawMessage(`[1,2,3]`)} {
		if crypt.IsSealedJSON(raw) {
			t.Errorf("IsSealedJSON(%q) = true, want false", raw)
		}

		if _, s, err := encNew.OpenJSON(raw, ad); err != nil || s {
			t.Errorf("OpenJSON(%q) = (sealed=%v, err=%v), want (false, nil)", raw, s, err)
		}
	}

	// Malformed __enc envelope returns ErrInvalid.
	for _, bad := range []json.RawMessage{
		json.RawMessage(`{"__enc":""}`),
		json.RawMessage(`{"__enc":123}`),
		json.RawMessage(`{"__enc":"not-a-valid-token"}`),
	} {
		if _, wasSealed, err := encNew.OpenJSON(bad, ad); !wasSealed || !errors.Is(err, crypt.ErrInvalid) {
			t.Errorf("OpenJSON(%s) = (sealed=%v, err=%v), want (true, ErrInvalid)", bad, wasSealed, err)
		}
	}

	// Empty payload refused by SealJSON.
	if _, err := encNew.SealJSON(json.RawMessage("   "), ad); err == nil {
		t.Error("SealJSON(empty) = nil, want error")
	}

	// Nil encrypter fails closed with ErrNoKey on SealJSON and on sealed OpenJSON.
	var nilEnc *crypt.Encrypter
	if _, err := nilEnc.SealJSON(plain, ad); !errors.Is(err, crypt.ErrNoKey) {
		t.Fatalf("nil.SealJSON = %v, want ErrNoKey", err)
	}

	if _, wasSealed, err := nilEnc.OpenJSON(sealed, ad); !wasSealed || !errors.Is(err, crypt.ErrNoKey) {
		t.Fatalf("nil.OpenJSON(sealed) = (%v, %v), want (true, ErrNoKey)", wasSealed, err)
	}

	// Nil encrypter still allows reading unsealed rows.
	if got, wasSealed, err := nilEnc.OpenJSON(
		unsealed,
		ad,
	); err != nil || wasSealed ||
		string(got) != string(unsealed) {
		t.Fatalf("nil.OpenJSON(unsealed) = (%s, %v, %v), want (%s, false, nil)", got, wasSealed, err, unsealed)
	}
}
