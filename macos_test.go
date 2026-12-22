package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiagnoseKeychainStateDetectsDeletedSignKeychain(t *testing.T) {
	dir := t.TempDir()
	backup := filepath.Join(dir, "login_renamed_3.keychain-db")
	if err := os.WriteFile(backup, []byte("fake-keychain"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := diagnoseKeychainState(
		`    "/private/tmp/dt-tf20.tV3Jbv/sign.keychain-db"`,
		"    \"/Users/tim.c/Library/Keychains/dt-tf20-10240.keychain-db\"\n    \"/Library/Keychains/System.keychain\"\n",
		dir,
	)
	if !st.Broken {
		t.Fatalf("expected keychain state to be broken")
	}
	if st.DefaultExists {
		t.Fatalf("expected deleted default keychain to report exists=false")
	}
	if st.RecoveryCandidate != backup {
		t.Fatalf("expected recovery candidate %q, got %q", backup, st.RecoveryCandidate)
	}
	if len(st.Problems) < 2 {
		t.Fatalf("expected multiple keychain problems, got %v", st.Problems)
	}
}

func TestDisableChromeRemoteDebuggingPreservesOtherKeys(t *testing.T) {
	dir := t.TempDir()
	ls := filepath.Join(dir, "Local State")
	orig := `{"browser":{"enabled_labs_experiments":["foo"]},"devtools":{"remote_debugging":{"user-enabled":true}}}`
	if err := os.WriteFile(ls, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	wasOn, bak, err := disableChromeRemoteDebuggingInFile(ls)
	if err != nil {
		t.Fatalf("disable failed: %v", err)
	}
	if !wasOn {
		t.Fatalf("expected wasOn=true")
	}
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("expected backup file to exist: %v", err)
	}
	afterOn, err := readChromeRemoteDebuggingFlag(ls)
	if err != nil {
		t.Fatalf("read after disable failed: %v", err)
	}
	if afterOn {
		t.Fatalf("expected remote debugging to be false after disable")
	}
}

func TestClassifyChromeDebugCaller(t *testing.T) {
	cases := map[string]string{
		"/Applications/ChatGPT.app/Contents/Resources/cua_node/bin/node_repl --require-browser-access":               "chatgpt-codex-browser-access",
		"/Users/tim.c/.codex/computer-use/Codex Computer Use.app/Contents/MacOS/SkyComputerUseService":               "codex-computer-use",
		"/Applications/Antigravity.app/Contents/Frameworks/Antigravity Helper.app/Contents/MacOS/Antigravity Helper": "antigravity-helper",
		"./bin/assembler dev --no-browser": "assembler-chrome",
		"/usr/bin/ssh-agent":               "",
	}
	for cmd, want := range cases {
		if got := classifyChromeDebugCaller(cmd); got != want {
			t.Fatalf("classifyChromeDebugCaller(%q) = %q, want %q", cmd, got, want)
		}
	}
}
