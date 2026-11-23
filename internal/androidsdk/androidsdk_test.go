package androidsdk

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAAPT2PicksTheNewestBuildTools(t *testing.T) {
	sdk := t.TempDir()
	for _, v := range []string{"4.0.0", "36.0.0", "36.1.0", "37.0.0-rc1", "35.0.0"} {
		dir := filepath.Join(sdk, "build-tools", v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if v == "35.0.0" {
			continue // no aapt2 in it
		}
		if err := os.WriteFile(filepath.Join(dir, "aapt2"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := AAPT2(sdk), filepath.Join(sdk, "build-tools", "36.1.0", "aapt2"); got != want {
		t.Errorf("AAPT2 = %q, want %q", got, want)
	}
	if got := AAPT2(""); got != "" {
		t.Errorf("AAPT2 with no SDK = %q", got)
	}
	if got := AAPT2(t.TempDir()); got != "" {
		t.Errorf("AAPT2 with no build-tools = %q", got)
	}
}

func TestRootTakesAndroidHomeFirst(t *testing.T) {
	home, other := t.TempDir(), t.TempDir()
	t.Setenv("ANDROID_HOME", home)
	t.Setenv("ANDROID_SDK_ROOT", other)
	if got := Root(); got != home {
		t.Errorf("Root = %q, want ANDROID_HOME %q", got, home)
	}
	t.Setenv("ANDROID_HOME", filepath.Join(home, "missing"))
	if got := Root(); got != other {
		t.Errorf("Root with ANDROID_HOME missing = %q, want ANDROID_SDK_ROOT %q", got, other)
	}
}
