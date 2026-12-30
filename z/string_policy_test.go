package z_test

import (
	"errors"
	"regexp"
	"testing"

	"github.com/AlexGalhardo/vukem/z"
)

func TestStringASCIIAlnumAndNoSpaces(t *testing.T) {
	t.Parallel()

	alnum := z.String().Trim().ToLower().Min(4).Max(16).ASCIIAlnum()
	got, err := alnum.Parse("  RoBoT01  ")
	if err != nil {
		t.Fatalf("Parse valid = %v", err)
	}
	if got != "robot01" {
		t.Errorf("Parse normalized = %q, want %q", got, "robot01")
	}

	for _, bad := range []string{"alex!", "ação1", "ab cd", ""} {
		if err := z.String().ASCIIAlnum().Check(bad); err == nil {
			t.Errorf("ASCIIAlnum().Check(%q) = nil, want error", bad)
		}
	}

	noSpaces := z.String().NoSpaces()
	if err := noSpaces.Check("hello_world"); err != nil {
		t.Errorf("NoSpaces().Check(valid) = %v", err)
	}
	for _, bad := range []string{"hello world", "a\tb", "a\nb", ""} {
		if err := noSpaces.Check(bad); err == nil {
			t.Errorf("NoSpaces().Check(%q) = nil, want error", bad)
		}
	}
}

func TestStringPatternAndPasswordPolicy(t *testing.T) {
	t.Parallel()

	re := regexp.MustCompile(`^[a-z]{3}-\d{2}$`)
	pat := z.String().Pattern(re, "Must match abc-12.")
	if err := pat.Check("abc-42"); err != nil {
		t.Fatalf("Pattern valid = %v", err)
	}
	err := pat.Check("BAD")
	var issues z.Issues
	if !errors.As(err, &issues) || len(issues) != 1 || issues[0].Message != "Must match abc-12." {
		t.Fatalf("Pattern invalid = %v, want custom message", err)
	}

	pw := z.String().PasswordPolicy(z.PasswordPolicy{
		Min:    8,
		Max:    32,
		Lower:  true,
		Upper:  true,
		Digit:  true,
		Symbol: true,
	})
	if err := pw.Check("Correct-9"); err != nil {
		t.Errorf("PasswordPolicy valid = %v", err)
	}

	err = pw.Check("short")
	if !errors.As(err, &issues) {
		t.Fatalf("PasswordPolicy weak = %v, want z.Issues", err)
	}
	wantKeys := map[string]bool{
		"too_small.string":  false,
		"string.has_upper":  false,
		"string.has_digit":  false,
		"string.has_symbol": false,
	}
	for _, iss := range issues {
		if _, ok := wantKeys[iss.Key]; ok {
			wantKeys[iss.Key] = true
		}
	}
	for k, seen := range wantKeys {
		if !seen {
			t.Errorf("PasswordPolicy weak missing issue key %q (got %+v)", k, issues)
		}
	}
}
