package controller

import (
	"crypto/fips140"
	"testing"
)

func TestPasswordMatches(t *testing.T) {
	password := `pencil's\`
	for name, test := range map[string]struct {
		stored string
		role   roleCredentials
		want   bool
	}{
		"scram":         {"SCRAM-SHA-256$4096:MDEyMzQ1Njc4OWFiY2RlZg==$Dbxo3y8SYudHomkC2ndY+SwppzuCWbjjHdm9jbEB8pw=:l4TGE38BRKOnCncotvbRLfWMXelbvJP3FWfyTAaSLls=", roleCredentials{"admin", password}, true},
		"other scram":   {"SCRAM-SHA-256$4096:MDEyMzQ1Njc4OWFiY2RlZg==$Dbxo3y8SYudHomkC2ndY+SwppzuCWbjjHdm9jbEB8pw=:l4TGE38BRKOnCncotvbRLfWMXelbvJP3FWfyTAaSLls=", roleCredentials{"admin", "pen"}, false},
		"md5":           {"md5a97eabaf245584a96bebf8ace989674d", roleCredentials{"admin", password}, !fips140.Enabled()},
		"md5 of others": {"md5a97eabaf245584a96bebf8ace989674d", roleCredentials{"postgres", password}, false},
		"no password":   {"", roleCredentials{"admin", password}, false},
		"damaged":       {"SCRAM-SHA-256$x:y$z", roleCredentials{"admin", password}, false},
	} {
		if got := passwordMatches(test.stored, test.role); got != test.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
	if got, want := quotePassword(password), ` E'pencil''s\\'`; got != want {
		t.Errorf("literal %s, want %s", got, want)
	}
	if got, want := quoteConnectionValue(password), `'pencil\'s\\'`; got != want {
		t.Errorf("connection value %s, want %s", got, want)
	}
}

func TestPasswordsAreCheckedEachTimeAnInstanceBecomesPrimary(t *testing.T) {
	calls, succeeds := 0, true
	ensure := func() bool { calls++; return succeeds }
	done := false
	for i, step := range []struct {
		primary, succeeds bool
		calls             int
	}{
		{false, true, 0}, // starts as a replica
		{true, false, 1}, // takes the lead, and loses it before the passwords are right
		{true, true, 2},  // tries again
		{true, true, 2},  // once is enough
		{false, true, 2},
		{true, true, 3}, // after another failover
	} {
		succeeds = step.succeeds
		done = checkPasswords(step.primary, done, ensure)
		if calls != step.calls {
			t.Errorf("step %d: %d checks, want %d", i, calls, step.calls)
		}
	}
}
