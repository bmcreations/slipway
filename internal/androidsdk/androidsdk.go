// Package androidsdk finds the Android SDK's tools that `slipway build`
// reads an APK with.
package androidsdk

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Root finds the Android SDK: ANDROID_HOME, then ANDROID_SDK_ROOT, then
// Android Studio's default install on macOS. It returns "" if none of them
// is a directory.
func Root() string {
	candidates := []string{os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT")}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "Library", "Android", "sdk"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && fi.IsDir() {
			return c
		}
	}
	return ""
}

// AAPT2 is aapt2 from the newest build-tools in sdk, or "" when there is
// none. Versions are compared as numbers, so 37.0.0 beats 4.0.0 and 36.1.0
// beats 36.0.0. A directory whose name is not a version, such as a preview,
// is skipped.
func AAPT2(sdk string) string {
	if sdk == "" {
		return ""
	}
	dirs, err := os.ReadDir(filepath.Join(sdk, "build-tools"))
	if err != nil {
		return ""
	}
	best, bestVer := "", []int(nil)
	for _, d := range dirs {
		ver, ok := parseVersion(d.Name())
		if !ok {
			continue
		}
		p := filepath.Join(sdk, "build-tools", d.Name(), "aapt2")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if bestVer == nil || versionLess(bestVer, ver) {
			best, bestVer = p, ver
		}
	}
	return best
}

func parseVersion(name string) ([]int, bool) {
	parts := strings.Split(name, ".")
	ver := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		ver[i] = n
	}
	return ver, true
}

func versionLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}
