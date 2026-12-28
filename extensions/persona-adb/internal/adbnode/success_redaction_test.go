package adbnode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestInstallSuccessRedactsHostPathsInStdoutAndStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock adb script requires POSIX sh")
	}
	fakeHome := filepath.Join(t.TempDir(), "private-home")
	t.Setenv("HOME", fakeHome)
	builds := filepath.Join(fakeHome, "builds")
	if err := os.MkdirAll(builds, 0o700); err != nil {
		t.Fatal(err)
	}
	apk := filepath.Join(builds, "release.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04"), 0o600); err != nil {
		t.Fatal(err)
	}
	adb := writeMockADB(t, `echo "Performing Streamed Install of `+apk+`"
echo "warning: using key $HOME/.android/adbkey from $0" >&2
exit 0
`)
	r := New(adb)
	res := r.Install(context.Background(), "emulator-5554", apk, true, 5)
	if !res.OK {
		t.Fatalf("Install failed unexpectedly: %+v", res)
	}
	for _, field := range []string{res.Stdout, res.Stderr} {
		if strings.Contains(field, fakeHome) || strings.Contains(field, builds) || strings.Contains(field, filepath.Dir(adb)) {
			t.Fatalf("successful Install leaked host path in output: %q", field)
		}
	}
	if !strings.Contains(res.Stdout, "release.apk") {
		t.Fatalf("expected redacted APK basename in stdout, got %q", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "~/.android/adbkey") {
		t.Fatalf("expected redacted home path in stderr, got %q", res.Stderr)
	}
}

func TestShellSuccessRedactsADBStderrDaemonPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock adb script requires POSIX sh")
	}
	fakeHome := filepath.Join(t.TempDir(), "private-home")
	t.Setenv("HOME", fakeHome)
	adb := writeMockADB(t, `echo "* daemon started using $0 and $HOME/.android/adbkey" >&2
echo "ok"
exit 0
`)
	r := New(adb)
	res := r.Shell(context.Background(), "emulator-5554", []string{"true"}, 5, 1024)
	if !res.OK {
		t.Fatalf("Shell failed unexpectedly: %+v", res)
	}
	if strings.Contains(res.Stderr, fakeHome) || strings.Contains(res.Stderr, filepath.Dir(adb)) {
		t.Fatalf("successful Shell leaked host path in stderr: %q", res.Stderr)
	}
	if !strings.Contains(res.Stderr, "~/.android/adbkey") {
		t.Fatalf("expected redacted home path in stderr, got %q", res.Stderr)
	}
}

func TestRedactHostTextProperty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout property")
	}
	fakeHome := filepath.Join(t.TempDir(), "home-prop")
	t.Setenv("HOME", fakeHome)
	r := New("")

	rapid.Check(t, func(rt *rapid.T) {
		userDir := rapid.StringMatching(`[a-z]{4,10}`).Draw(rt, "userDir")
		apkName := rapid.StringMatching(`[a-z]{3,8}\.apk`).Draw(rt, "apkName")
		adbName := rapid.StringMatching(`adb[a-z0-9]{0,4}`).Draw(rt, "adbName")
		prefix := rapid.StringMatching(`[A-Za-z0-9 :_-]{0,20}`).Draw(rt, "prefix")
		suffix := rapid.StringMatching(`[A-Za-z0-9 :_-]{0,20}`).Draw(rt, "suffix")

		apkDir := filepath.Join(fakeHome, userDir)
		apkPath := filepath.Join(apkDir, apkName)
		binPath := filepath.Join(fakeHome, "sdk", "platform-tools", adbName)
		uncleanBin := fakeHome + "/sdk/tmp/../platform-tools/" + adbName
		raw := prefix + " " + binPath + " " + apkPath + " " + filepath.Join(fakeHome, ".android", "adbkey") + " " + suffix

		got := r.redactHostText(raw, uncleanBin, apkPath)
		if strings.Contains(got, fakeHome) {
			rt.Fatalf("home dir leaked: %q", got)
		}
		if strings.Contains(got, apkDir) {
			rt.Fatalf("apk parent dir leaked: %q", got)
		}
		if strings.Contains(got, filepath.Dir(binPath)) {
			rt.Fatalf("bin parent dir leaked: %q", got)
		}
		if !strings.Contains(got, apkName) {
			rt.Fatalf("apk basename lost: %q", got)
		}
		if !strings.Contains(got, adbName) {
			rt.Fatalf("adb basename lost: %q", got)
		}
	})
}
