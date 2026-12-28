package appsim

// authz_scenario_test.go - the issue #39 end-to-end scenario against a REAL
// keystone server (real RegisterRoutes mux + real store-backed auth keys):
// the host mints a pairing code, the remote phone redeems it and mutates a
// folder, the host revokes the key, and the phone silently drops to the
// keyless read/control cap - the plan's acceptance scenario.
//
// "Remote" is simulated by a wrapper that rewrites RemoteAddr for requests
// carrying the phone's keystoneId (the server's gate reads the source host).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// --- minimal keystone dependencies (real server, stubbed deps) ----------------

// scenarioSettings, scenarioDevices and noopReg are the package's shared
// store-backed keystone stubs (defined in appsim_test.go) and are reused here
// so this scenario tracks the current keystone interfaces automatically. Only
// the folder-recording library stub is scenario-specific (authzLibrary), so it
// carries the full keystone.Library method set below.
type authzLibrary struct {
	mu   sync.Mutex
	dirs []keystone.WatchedDir
}

func (l *authzLibrary) IsScanning() bool                    { return false }
func (l *authzLibrary) WatcherStats() keystone.WatcherStats { return keystone.WatcherStats{} }
func (l *authzLibrary) ScanProgress() keystone.ScanProgress {
	return keystone.ScanProgress{}
}
func (l *authzLibrary) LastSyncDate() int64 { return 0 }
func (l *authzLibrary) ScanByPriority()     {}
func (l *authzLibrary) GetLibraryList() ([]*keystone.LibraryDoc, error) {
	return nil, nil
}
func (l *authzLibrary) GetWatchedDirectories() ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.dirs))
	for _, d := range l.dirs {
		out = append(out, d.Path)
	}
	return out, nil
}
func (l *authzLibrary) GetWatchedDirectoryInfos() ([]keystone.WatchedDir, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]keystone.WatchedDir(nil), l.dirs...), nil
}
func (l *authzLibrary) AddDirectory(dir string, minDurationSec int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range l.dirs {
		if d.Path == dir {
			return nil
		}
	}
	l.dirs = append(l.dirs, keystone.WatchedDir{Path: dir, MinDuration: minDurationSec})
	return nil
}
func (l *authzLibrary) SetMinDuration(dir string, minDurationSec int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, d := range l.dirs {
		if d.Path == dir {
			l.dirs[i].MinDuration = minDurationSec
		}
	}
	return nil
}
func (l *authzLibrary) RemoveDirectory(dir string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.dirs[:0]
	for _, d := range l.dirs {
		if d.Path != dir {
			out = append(out, d)
		}
	}
	l.dirs = out
	return nil
}

// The remaining keystone.Library methods are not exercised by this scenario;
// they exist so authzLibrary satisfies the full (post-merge) interface.
func (l *authzLibrary) GetFirstUnwatchedEpisode(probe keystone.WatchedProber, normalizedName, season string) (*keystone.LibraryDoc, bool, error) {
	return nil, false, nil
}
func (l *authzLibrary) Readiness(path string) (keystone.InProgressStream, bool) {
	return keystone.InProgressStream{}, false
}
func (l *authzLibrary) HideByPath(path string) error   { return nil }
func (l *authzLibrary) UnhideByPath(path string) error { return nil }
func (l *authzLibrary) ListHidden() ([]keystone.HiddenEntry, error) {
	return nil, nil
}

// newScenarioServer builds a REAL keystone server over stubbed deps + a real
// store-backed auth-key DB, served behind a wrapper that classifies the phone
// (by keystoneId) as remote. Returns the server URL and the library stub.
func newScenarioServer(t *testing.T, phoneID string) (*httptest.Server, *authzLibrary) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	lib := &authzLibrary{}
	ks := keystone.NewWithOptions(
		&scenarioSettings{s: st.Settings()},
		&scenarioDevices{d: st.Devices()},
		lib,
		noopReg{},
		keystone.Options{AutoPair: true},
	)
	ks.Auth = &ksAuthScenario{a: st.AuthKeys()}
	t.Cleanup(ks.Close)

	// The wrapper simulates the phone arriving from the LAN while every other
	// caller (the host) stays on loopback.
	remote := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("keystoneId") == phoneID {
			r.RemoteAddr = "192.168.1.99:54321"
		}
		ks.Handler().ServeHTTP(w, r)
	})
	srv := httptest.NewServer(remote)
	t.Cleanup(srv.Close)
	return srv, lib
}

// ksAuthScenario adapts the store's auth keys to the keystone interface.
type ksAuthScenario struct{ a *store.AuthKeys }

func (k *ksAuthScenario) Issue(label, keystoneID, platform, deviceID string, scopes []string, ttl time.Duration) (string, keystone.AuthKey, error) {
	plaintext, key, err := k.a.Issue(label, keystoneID, platform, deviceID, scopes, ttl)
	return plaintext, keystone.AuthKey{
		KeyID: key.KeyID, Label: key.Label, KeystoneID: key.KeystoneID,
		Platform: key.Platform, DeviceID: key.DeviceID, Scopes: key.Scopes,
		DateAdded: key.DateAdded, DateExpires: key.DateExpires,
		LastUsed: key.LastUsed, Revoked: key.Revoked,
	}, err
}
func (k *ksAuthScenario) List() ([]keystone.AuthKey, error) {
	keys, err := k.a.List()
	if err != nil {
		return nil, err
	}
	out := make([]keystone.AuthKey, 0, len(keys))
	for _, kk := range keys {
		out = append(out, keystone.AuthKey{
			KeyID: kk.KeyID, Label: kk.Label, KeystoneID: kk.KeystoneID,
			Platform: kk.Platform, DeviceID: kk.DeviceID, Scopes: kk.Scopes,
			DateAdded: kk.DateAdded, DateExpires: kk.DateExpires,
			LastUsed: kk.LastUsed, Revoked: kk.Revoked,
		})
	}
	return out, nil
}
func (k *ksAuthScenario) LookupByToken(plaintext string) (*keystone.AuthKey, error) {
	kk, err := k.a.LookupByToken(plaintext)
	if err != nil || kk == nil {
		return nil, err
	}
	return &keystone.AuthKey{
		KeyID: kk.KeyID, Label: kk.Label, KeystoneID: kk.KeystoneID,
		Platform: kk.Platform, DeviceID: kk.DeviceID, Scopes: kk.Scopes,
		DateAdded: kk.DateAdded, DateExpires: kk.DateExpires,
		LastUsed: kk.LastUsed, Revoked: kk.Revoked,
	}, nil
}
func (k *ksAuthScenario) GetByID(keyID string) (*keystone.AuthKey, error) {
	kk, err := k.a.GetByID(keyID)
	if err != nil || kk == nil {
		return nil, err
	}
	return &keystone.AuthKey{
		KeyID: kk.KeyID, Label: kk.Label, KeystoneID: kk.KeystoneID,
		Platform: kk.Platform, DeviceID: kk.DeviceID, Scopes: kk.Scopes,
		DateAdded: kk.DateAdded, DateExpires: kk.DateExpires,
		LastUsed: kk.LastUsed, Revoked: kk.Revoked,
	}, nil
}
func (k *ksAuthScenario) Revoke(keyID string) error { return k.a.Revoke(keyID) }
func (k *ksAuthScenario) Rotate(keyID string) (string, error) {
	return k.a.Rotate(keyID)
}
func (k *ksAuthScenario) Touch(keyID string) error { return k.a.Touch(keyID) }
func (k *ksAuthScenario) ByKeystoneID(keystoneID string) ([]keystone.AuthKey, error) {
	keys, err := k.a.ByKeystoneID(keystoneID)
	if err != nil {
		return nil, err
	}
	out := make([]keystone.AuthKey, 0, len(keys))
	for _, kk := range keys {
		out = append(out, keystone.AuthKey{
			KeyID: kk.KeyID, Label: kk.Label, KeystoneID: kk.KeystoneID,
			Platform: kk.Platform, DeviceID: kk.DeviceID, Scopes: kk.Scopes,
			DateAdded: kk.DateAdded, DateExpires: kk.DateExpires,
			LastUsed: kk.LastUsed, Revoked: kk.Revoked,
		})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// The scenario
// ---------------------------------------------------------------------------

func TestAuthorizedRemoteClientScenario(t *testing.T) {
	ctx := context.Background()
	const phoneID = "phone-uuid-1"
	srv, lib := newScenarioServer(t, phoneID)

	// The phone pairs (read/control grant - keyless) then redeems a code.
	phone := NewClient(srv.URL)
	phone.KeystoneID = phoneID
	if _, err := phone.Pair(ctx, "Pixel"); err != nil {
		t.Fatalf("pair: %v", err)
	}

	// Host: mint a pairing code (localhost → T3 allowed without a key).
	host := NewClient(srv.URL) // no keystoneId → loopback wrapper keeps it local
	pc, err := host.PairCode(ctx, "Pixel", "android", "dev-7", phoneID, "")
	if err != nil {
		t.Fatalf("pair-code: %v", err)
	}
	if len(pc.Code) != 6 {
		t.Fatalf("code %q, want 6 digits", pc.Code)
	}

	// The remote phone redeems the code and gains the manage-folders key.
	kr, err := phone.RedeemCode(ctx, pc.Code)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if kr.Key == "" || phone.Key != kr.Key {
		t.Fatalf("redeem did not store the key: %+v (client key %q)", kr, phone.Key)
	}

	// Remote mutation now works.
	if b, err := phone.AddDirectory(ctx, "/media/shows", 0); err != nil || !b.Success {
		t.Fatalf("add directory with key: %+v %v", b, err)
	}
	if dirs, err := lib.GetWatchedDirectories(); err != nil || len(dirs) != 1 || dirs[0] != "/media/shows" {
		t.Fatalf("watched dirs = %v (%v), want [/media/shows]", dirs, err)
	}

	// Host revokes the key.
	if b, err := host.RevokeKey(ctx, kr.KeyID); err != nil || !b.Success {
		t.Fatalf("revoke: %+v %v", b, err)
	}

	// The very next remote mutation is refused (401 key-required) and the
	// client silently falls back to the keyless read/control cap.
	_, err = phone.AddDirectory(ctx, "/media/movies", 0)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("post-revoke add directory: err = %v, want HTTP 401", err)
	}
	_, err = phone.Directories(ctx) // T2 - also refused
	if err == nil {
		t.Fatalf("post-revoke /directories: expected 401")
	}
	st, err := phone.Status(ctx) // T0 - keyless read still works
	if err != nil || !st.Success {
		t.Fatalf("post-revoke /status: %+v %v", st, err)
	}
	// T1 - the control cap stays reachable: the gate answers 200 (the
	// success:false here is the no-session transport answer, not a gate
	// refusal - err != nil only on a non-200 status).
	if _, err := phone.Play(ctx); err != nil {
		t.Fatalf("post-revoke /play: %v (want HTTP 200 through the gate)", err)
	}
	// The revoked key did not mutate the library.
	if dirs, err := lib.GetWatchedDirectories(); err != nil || len(dirs) != 1 {
		t.Fatalf("watched dirs after revoke = %v (%v), want only [/media/shows]", dirs, err)
	}

	// The host's management surface lists the key as revoked.
	keys, err := host.ListKeys(ctx)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	found := false
	for _, k := range keys.Keys {
		if k.KeyID == kr.KeyID {
			found = true
			if !k.Revoked || k.Label != "Pixel" || k.DeviceID != "dev-7" || k.KeystoneID != phoneID {
				t.Fatalf("listed key record: %+v", k)
			}
		}
	}
	if !found {
		t.Fatalf("key %s missing from /keys list", kr.KeyID)
	}
}
