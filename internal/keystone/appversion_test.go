package keystone

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

// The server tells TVs which app version it serves (Settings' "update available",
// and the app picks the server with the highest code to update from), so the
// constants must match the manifest the embedded APK is built from.
func TestApkVersionMatchesManifest(t *testing.T) {
	b, err := os.ReadFile("../../tools/upcast-tv/AndroidManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	code := regexp.MustCompile(`android:versionCode="(\d+)"`).FindSubmatch(b)
	name := regexp.MustCompile(`android:versionName="([^"]+)"`).FindSubmatch(b)
	if code == nil || name == nil {
		t.Fatal("manifest has no versionCode/versionName")
	}
	if c, _ := strconv.Atoi(string(code[1])); c != ApkVersionCode {
		t.Errorf("ApkVersionCode = %d, manifest versionCode = %d", ApkVersionCode, c)
	}
	if string(name[1]) != ApkVersion {
		t.Errorf("ApkVersion = %q, manifest versionName = %q", ApkVersion, name[1])
	}
}
