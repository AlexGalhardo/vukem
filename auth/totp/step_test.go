package totp_test

import (
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/auth/totp"
)

func TestCodeAtStepAndReplayProtectionWorkflow(t *testing.T) {
	t.Parallel()

	secret, err := totp.GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret() = %v", err)
	}

	now := time.Unix(1_700_000_000, 0)
	step := totp.StepAt(now, totp.Options{})
	if step != now.Unix()/30 {
		t.Fatalf("StepAt() = %d, want %d", step, now.Unix()/30)
	}

	if got := totp.StepAt(now, totp.Options{Period: 500 * time.Millisecond}); got != 0 {
		t.Errorf("StepAt(invalid period) = %d, want 0", got)
	}

	// Enrol with step-1 and immediately sign in with step inside the same 30s window.
	enrolCode, err := totp.CodeAtStep(secret, step-1, totp.Options{})
	if err != nil {
		t.Fatalf("CodeAtStep(step-1) = %v", err)
	}
	lastStep, ok := totp.Validate(secret, enrolCode, now, 0, totp.Options{})
	if !ok || lastStep != step-1 {
		t.Fatalf("Validate(enrol) = (%d, %v), want (%d, true)", lastStep, ok, step-1)
	}

	// Replaying the enrolment code fails.
	if _, ok := totp.Validate(secret, enrolCode, now, lastStep, totp.Options{}); ok {
		t.Error("Validate(replay enrolCode) = true, want false")
	}

	// Immediate sign-in at current step succeeds.
	loginCode, err := totp.CodeAtStep(secret, step, totp.Options{})
	if err != nil {
		t.Fatalf("CodeAtStep(step) = %v", err)
	}
	nextStep, ok := totp.Validate(secret, loginCode, now, lastStep, totp.Options{})
	if !ok || nextStep != step {
		t.Fatalf("Validate(login) = (%d, %v), want (%d, true)", nextStep, ok, step)
	}
}
