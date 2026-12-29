package crypt

import (
	"bytes"
	"encoding/json"
	"errors"
)

// EnvelopeKey is the single JSON property name used by [Encrypter.SealJSON]
// and [Encrypter.OpenJSON] when wrapping a sealed ciphertext inside a JSON
// column: {"__enc":"<token>"}.
const EnvelopeKey = "__enc"

type sealedEnvelope struct {
	Enc string `json:"__enc"`
}

// SealJSON encrypts raw with ad and wraps the resulting token in a single-key
// JSON object ({"__enc":"<token>"}), suitable for storing in JSON/TEXT columns
// that hold a mix of sealed and plaintext payloads. Unlike [Encrypter.Seal],
// SealJSON returns [ErrNoKey] instead of panicking when e is nil.
func (e *Encrypter) SealJSON(raw json.RawMessage, ad []byte) (json.RawMessage, error) {
	if e == nil {
		return nil, ErrNoKey
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("crypt: SealJSON requires non-empty JSON payload")
	}

	token := e.Seal(trimmed, ad)

	encoded, err := json.Marshal(sealedEnvelope{Enc: token})
	if err != nil {
		return nil, err
	}

	return json.RawMessage(encoded), nil
}

// IsSealedJSON reports whether stored is a single-key {"__enc":"<non-empty>"}
// envelope produced by [Encrypter.SealJSON].
func IsSealedJSON(stored json.RawMessage) bool {
	_, ok := extractEnvelopeToken(stored)
	return ok
}

// OpenJSON inspects stored: if it is a {"__enc":"<token>"} envelope, it opens
// the token with ad and returns (plaintext, true, nil); if it is ordinary
// unsealed JSON (for example, a non-secret row or legacy plaintext during a
// rolling upgrade), it returns (stored, false, nil) without touching e.
//
// Malformed envelopes or authentication failures return [ErrInvalid]; a nil
// Encrypter on a sealed envelope returns [ErrNoKey].
func (e *Encrypter) OpenJSON(stored json.RawMessage, ad []byte) (plain json.RawMessage, sealed bool, err error) {
	trimmed := bytes.TrimSpace(stored)
	if len(trimmed) == 0 {
		return stored, false, nil
	}

	fields, ok := parseEnvelopeFields(trimmed)
	if !ok {
		return stored, false, nil
	}

	rawToken, hasEnc := fields[EnvelopeKey]
	if !hasEnc || len(fields) != 1 {
		return stored, false, nil
	}

	var token string
	if unmarshalErr := json.Unmarshal(rawToken, &token); unmarshalErr != nil || token == "" {
		return nil, true, ErrInvalid
	}

	if e == nil {
		return nil, true, ErrNoKey
	}

	opened, err := e.Open(token, ad)
	if err != nil {
		return nil, true, err
	}

	return json.RawMessage(opened), true, nil
}

func parseEnvelopeFields(trimmed []byte) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, false
	}

	return fields, true
}

func extractEnvelopeToken(stored json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(stored)
	if len(trimmed) == 0 {
		return "", false
	}

	fields, ok := parseEnvelopeFields(trimmed)
	if !ok {
		return "", false
	}

	rawToken, hasEnc := fields[EnvelopeKey]
	if !hasEnc || len(fields) != 1 {
		return "", false
	}

	var token string
	if err := json.Unmarshal(rawToken, &token); err != nil || token == "" {
		return "", false
	}

	return token, true
}
