package cmd

import (
	"bytes"
	"testing"
)

func TestUsageErrorsExit2(t *testing.T) {
	for _, args := range [][]string{
		{"nope"},
		{"mr", "get"},
		{"inbox", "extra"},
		{"mr", "wait", "a/b!1", "--on", "nope"},
		{"mr", "get", "a/b!1", "--no-such-flag"},
		{"mr", "get", "a/b!1", "--cursor", "garbage"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2 (stderr: %s)", args, code, stderr.String())
		}
	}
}

func TestWatchUsageErrorsExit2(t *testing.T) {
	for _, args := range [][]string{
		{"mr", "watch"},
		{"mr", "watch", "a/b!1", "--on", "nope"},
		{"mr", "watch", "a/b!1", "--cursor", "garbage"},
		{"mr", "watch", "a/b!1", "--interval", "1s"},
		{"inbox", "watch", "--role", "nope"},
		{"inbox", "watch", "--since", "yesterday"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(args, &stdout, &stderr); code != 2 {
			t.Errorf("%v: exit %d, want 2 (stderr: %s)", args, code, stderr.String())
		}
	}
}

func TestStateKeyIgnoresOrderRepeatsAndAt(t *testing.T) {
	if a, b := stateKey([]string{"todo", "review", "todo"}), stateKey([]string{"review", "todo"}); a != b {
		t.Errorf("%q != %q", a, b)
	}
	if a, b := stateKey([]string{"@bob"}), stateKey([]string{"bob"}); a != b {
		t.Errorf("%q != %q", a, b)
	}
}
