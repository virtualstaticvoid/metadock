package main

import (
	"testing"
)

func TestFingerprint(t *testing.T) {
	home := newAWSHome(t)
	files, err := defaultAWSFiles()
	if err != nil {
		t.Fatal(err)
	}

	previous := files.fingerprint()
	step := func(name string, wantChange bool, change func()) {
		t.Helper()
		change()
		current := files.fingerprint()
		if changed := current != previous; changed != wantChange {
			t.Errorf("%s: changed = %v, want %v", name, changed, wantChange)
		}
		previous = current
	}

	step("nothing", false, func() {})
	step("create config", true, func() { home.write("config", "[default]\n") })
	step("create credentials", true, func() { home.write("credentials", "aaa") })
	step("edit, same size", true, func() { home.write("credentials", "bbb") })
	step("rewrite, same content", false, func() { home.write("credentials", "bbb") })
	step("write temporary file", false, func() { home.write("credentials.tmp", "ccc") })
	step("atomic rename", true, func() { home.rename("credentials.tmp", "credentials") })
	step("delete", true, func() { home.remove("credentials") })
	step("recreate", true, func() { home.write("credentials", "ccc") })
	step("create SSO cache", true, func() { home.write("sso/cache/a.json", "{}") })
	step("update SSO token", true, func() { home.write("sso/cache/a.json", "{ }") })
	step("another SSO token", true, func() { home.write("sso/cache/b.json", "{}") })
	step("delete SSO token", true, func() { home.remove("sso/cache/b.json") })
	step("create login cache", true, func() { home.write("login/cache/a.json", "{}") })
	step("unrelated files", false, func() {
		home.write("cli/cache/a.json", "{}")
		home.write("sso/cache/a.txt", "{}")
		home.write("readme", "")
	})
}

func TestFingerprintHonoursEnvironment(t *testing.T) {
	home := newAWSHome(t)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", home.path("elsewhere/credentials"))
	t.Setenv("AWS_LOGIN_CACHE_DIRECTORY", home.path("elsewhere/login"))
	files, err := defaultAWSFiles()
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"elsewhere/credentials", "elsewhere/login/a.json"} {
		before := files.fingerprint()
		home.write(name, "changed")
		if files.fingerprint() == before {
			t.Errorf("change to %s wasn't detected", name)
		}
	}
}
