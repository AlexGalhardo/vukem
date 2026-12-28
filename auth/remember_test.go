package auth_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/auth"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/schema"
)

type plainUser struct{ id string }

func (u plainUser) AuthID() string { return u.id }

type versionedUser struct {
	id      string
	version int64
}

func (u versionedUser) AuthID() string            { return u.id }
func (u versionedUser) AuthSessionVersion() int64 { return u.version }

func newRememberDB(t *testing.T) *database.DB {
	t.Helper()

	db, err := database.Open(t.Context(), "sqlite::memory:")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	s := schema.New(t.Context(), db)
	if err := s.Create("remember_tokens", func(tb *schema.Table) {
		tb.String("id").Unique()
		tb.String("user_id")
		tb.String("hash")
		tb.Timestamp("expires_at")
	}); err != nil {
		t.Fatal(err)
	}

	return db
}

func TestRememberStore_IssueAndRedeem(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	store := auth.NewRememberStore(db)

	raw, err := store.Issue(t.Context(), plainUser{id: "42"}, 24*time.Hour)
	if err != nil {
		t.Fatalf("Issue = %v", err)
	}

	id, secret, ok := strings.Cut(raw, ".")
	if !ok || id == "" || secret == "" {
		t.Fatalf("Issue returned malformed token %q", raw)
	}

	// Only SHA-256(secret) is stored, never the plain secret.
	var storedHash string
	if err := db.QueryRowContext(t.Context(),
		"SELECT hash FROM remember_tokens WHERE id = ?", id).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(storedHash, secret) || len(storedHash) != 64 {
		t.Fatalf("stored hash = %q, want 64-hex SHA-256 digest without secret", storedHash)
	}

	userID, err := store.Redeem(t.Context(), raw)
	if err != nil {
		t.Fatalf("Redeem = %v", err)
	}

	if userID != "42" {
		t.Errorf("Redeem userID = %q, want %q", userID, "42")
	}

	// Invalid arguments fail closed.
	for _, tc := range []struct {
		name string
		user interface{ AuthID() string }
		ttl  time.Duration
	}{
		{"nil user", nil, time.Hour},
		{"empty AuthID", plainUser{id: ""}, time.Hour},
		{"zero ttl", plainUser{id: "42"}, 0},
		{"negative ttl", plainUser{id: "42"}, -time.Minute},
	} {
		if _, err := store.Issue(t.Context(), tc.user, tc.ttl); err == nil {
			t.Errorf("Issue(%s) = nil error, want error", tc.name)
		}
	}
}

func TestSecurity_A07_RememberStoreRejectsWrongAndMalformedTokens(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	store := auth.NewRememberStore(db)

	raw, err := store.Issue(t.Context(), plainUser{id: "7"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	id, _, _ := strings.Cut(raw, ".")

	for _, bad := range []string{"", "nodot", ".secret", "id.", "unknown.secret"} {
		if _, err := store.Redeem(t.Context(), bad); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("Redeem(%q) = %v, want ErrInvalidToken", bad, err)
		}
	}

	// Wrong secret on a valid id fails closed AND burns the token so a later
	// presentation of the real token cannot succeed.
	if _, err := store.Redeem(t.Context(), id+".wrongsecret"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("Redeem(wrong secret) = %v, want ErrInvalidToken", err)
	}

	if _, err := store.Redeem(t.Context(), raw); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("Redeem(real token after failed attempt) = %v, want ErrInvalidToken", err)
	}
}

func TestSecurity_A07_RememberStoreSingleUseAndConcurrentReplay(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	store := auth.NewRememberStore(db)

	// Sequential replay fails closed.
	tok, err := store.Issue(t.Context(), plainUser{id: "9"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Redeem(t.Context(), tok); err != nil {
		t.Fatalf("first Redeem = %v", err)
	}

	if _, err := store.Redeem(t.Context(), tok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("replayed Redeem = %v, want ErrInvalidToken", err)
	}

	// Concurrent replay has exactly one winner.
	for range 10 {
		raw, err := store.Issue(t.Context(), plainUser{id: "9"}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		const workers = 12

		start := make(chan struct{})

		var (
			wg   sync.WaitGroup
			wins atomic.Int32
		)

		for range workers {
			wg.Go(func() {
				<-start

				if uid, err := store.Redeem(t.Context(), raw); err == nil && uid == "9" {
					wins.Add(1)
				}
			})
		}

		close(start)
		wg.Wait()

		if got := wins.Load(); got != 1 {
			t.Fatalf("concurrent Redeem wins = %d, want 1", got)
		}
	}
}

func TestSecurity_A07_RememberStoreExpiry(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	store := auth.NewRememberStore(db)
	store.Now = func() time.Time { return now }

	raw, err := store.Issue(t.Context(), plainUser{id: "5"}, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// Exactly at expiry is already expired (!expires.After(now)).
	now = now.Add(10 * time.Minute)

	if _, err := store.Redeem(t.Context(), raw); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("Redeem at expiry = %v, want ErrInvalidToken", err)
	}

	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM remember_tokens").Scan(&count); err != nil {
		t.Fatal(err)
	}

	if count != 0 {
		t.Errorf("remaining remember_tokens after expired redeem = %d, want 0", count)
	}
}

func TestSecurity_A07_RememberStoreSessionVersionBinding(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	store := auth.NewRememberStore(db)

	// Token issued at version 0 fails once the user's version bumps to 1.
	tokV0, err := store.Issue(t.Context(), versionedUser{id: "11", version: 0}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.RedeemWithVersion(t.Context(), tokV0, func(context.Context, string) (int64, error) {
		return 1, nil
	})
	if !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("RedeemWithVersion after bump = %v, want ErrInvalidToken", err)
	}

	// Token issued at version 2 fails closed under plain Redeem (version 0).
	tokV2Plain, err := store.Issue(t.Context(), versionedUser{id: "11", version: 2}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Redeem(t.Context(), tokV2Plain); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("plain Redeem on version-2 token = %v, want ErrInvalidToken", err)
	}

	// Token issued at version 2 succeeds with matching version 2.
	tokV2, err := store.Issue(t.Context(), versionedUser{id: "11", version: 2}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	uid, err := store.RedeemWithVersion(t.Context(), tokV2, func(_ context.Context, userID string) (int64, error) {
		if userID != "11" {
			return 0, auth.ErrUserNotFound
		}

		return 2, nil
	})
	if err != nil || uid != "11" {
		t.Fatalf("RedeemWithVersion(v2) = %q, %v; want 11, nil", uid, err)
	}

	// Deleted user (ErrUserNotFound / sql.ErrNoRows) burns token and returns ErrInvalidToken.
	tokGone, err := store.Issue(t.Context(), versionedUser{id: "12", version: 1}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.RedeemWithVersion(t.Context(), tokGone, func(context.Context, string) (int64, error) {
		return 0, sql.ErrNoRows
	})
	if !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("RedeemWithVersion(missing user) = %v, want ErrInvalidToken", err)
	}

	// Store outage during version lookup returns the error AND keeps the token intact.
	tokOutage, err := store.Issue(t.Context(), versionedUser{id: "13", version: 3}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	outage := errors.New("database unavailable")

	_, err = store.RedeemWithVersion(t.Context(), tokOutage, func(context.Context, string) (int64, error) {
		return 0, outage
	})
	if !errors.Is(err, outage) {
		t.Fatalf("RedeemWithVersion(outage) = %v, want %v", err, outage)
	}

	uid, err = store.RedeemWithVersion(t.Context(), tokOutage, func(context.Context, string) (int64, error) {
		return 3, nil
	})
	if err != nil || uid != "13" {
		t.Fatalf("RedeemWithVersion after recovery = %q, %v; want 13, nil", uid, err)
	}
}

func TestRememberStore_RevokeAndRevokeAll(t *testing.T) {
	t.Parallel()

	db := newRememberDB(t)
	store := auth.NewRememberStore(db)

	desktop, err := store.Issue(t.Context(), versionedUser{id: "1", version: 2}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	phone, err := store.Issue(t.Context(), versionedUser{id: "1", version: 2}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	other, err := store.Issue(t.Context(), plainUser{id: "2"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Revoke removes only the named token, even when version > 0.
	if err := store.Revoke(t.Context(), desktop); err != nil {
		t.Fatalf("Revoke(desktop) = %v", err)
	}

	// Idempotent on malformed, empty, or already-revoked tokens.
	for _, noop := range []string{"", "nodot", ".secret", "id.", desktop} {
		if err := store.Revoke(t.Context(), noop); err != nil {
			t.Errorf("Revoke(%q) = %v, want nil", noop, err)
		}
	}

	if _, err := store.RedeemWithVersion(t.Context(), desktop, func(context.Context, string) (int64, error) {
		return 2, nil
	}); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("Redeem(revoked desktop) = %v, want ErrInvalidToken", err)
	}

	// Phone token of user 1 and token of user 2 remain valid.
	if err := store.RevokeAll(t.Context(), ""); err != nil {
		t.Fatalf("RevokeAll(empty) = %v", err)
	}

	if err := store.RevokeAll(t.Context(), "1"); err != nil {
		t.Fatalf("RevokeAll(1) = %v", err)
	}

	if _, err := store.RedeemWithVersion(t.Context(), phone, func(context.Context, string) (int64, error) {
		return 2, nil
	}); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("Redeem(revoked phone) = %v, want ErrInvalidToken", err)
	}

	if uid, err := store.Redeem(t.Context(), other); err != nil || uid != "2" {
		t.Errorf("Redeem(other user) = %q, %v; want 2, nil", uid, err)
	}
}
