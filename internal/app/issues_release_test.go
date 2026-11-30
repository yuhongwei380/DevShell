package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/ssh"
)

func issueRequest(t *testing.T, a *App, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "http://wails.localhost"+path, bytes.NewReader(data))
	req.Header.Set("X-CloudShell-Token", a.Token())
	w := httptest.NewRecorder()
	a.Handler(fstest.MapFS{"index.html": {Data: []byte("fixture")}}).ServeHTTP(w, req)
	return w
}
func TestQuickSSHParsing(t *testing.T) {
	for _, tc := range []struct {
		input, host, user string
		port, verbose     int
	}{
		{"alice@example.com", "example.com", "alice", 22, 0}, {"ssh -p 2222 alice@example.com", "example.com", "alice", 2222, 0},
		{"ssh -l admin localhost -p 2022", "localhost", "admin", 2022, 0}, {"root@[2001:db8::1]:2200", "2001:db8::1", "root", 2200, 0}, {"ssh root@2001:db8::1", "2001:db8::1", "root", 22, 0},
		{"ssh -vvv alice@example.com", "example.com", "alice", 22, 3}, {"ssh -v -vv -p 2222 alice@example.com", "example.com", "alice", 2222, 3},
		{"ssh -vvvvvvv alice@example.com", "example.com", "alice", 22, 3}, {"alice@example.com -vv", "example.com", "alice", 22, 2},
	} {
		p, err := parseQuickSSH(tc.input)
		if err != nil || p.Host != tc.host || p.User != tc.user || p.Port != tc.port || p.Verbose != tc.verbose {
			t.Fatalf("%q: %+v %v", tc.input, p, err)
		}
	}
	for _, input := range []string{"", "ssh", "ssh -p 0 host", "ssh -p 65536 host", "ssh -p abc host", "ssh -p", "ssh -o ProxyCommand=evil host", "ssh a@host;evil", "ssh a@host command", "ssh a@host\nping x", "@host", "a@-host", "ssh a@host:abc", "ping localhost"} {
		if _, err := parseQuickSSH(input); err == nil {
			t.Fatalf("unsafe/invalid connection accepted: %q", input)
		}
	}
}
func TestQuickConnectionOnlyPersistsWhenExplicitlySaved(t *testing.T) {
	a, host, port := authenticationFixture(t, &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) { return nil, nil }})
	before := a.store.List()
	response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]any{"command": "ssh -p " + strconvI(port) + " demo@" + host})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	var p Profile
	json.Unmarshal(response.Body.Bytes(), &p)
	if !p.Temporary || p.ID == "" || len(a.store.List().Servers) != len(before.Servers) {
		t.Fatal("temporary connection was saved")
	}
	if issueRequest(t, a, "POST", "/api/quick-connect/"+p.ID+"/save", map[string]string{"name": "too soon"}).Code == 200 {
		t.Fatal("unconnected profile saved")
	}
	session, err := a.Connect(context.Background(), p.ID, "synthetic-only")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.store.Get(p.ID); err == nil {
		t.Fatal("connect implicitly persisted profile")
	}
	if a.configWithQuickProfiles().TemporaryServers[0].Secret != "" {
		t.Fatal("temporary secret exposed")
	}
	response = issueRequest(t, a, "POST", "/api/quick-connect/"+p.ID+"/save", map[string]any{"name": "Saved quick session", "group": "Quick", "remember": false, "secret": "must not persist"})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	saved, err := a.store.Get(p.ID)
	if err != nil || saved.Temporary || saved.Name != "Saved quick session" || saved.Secret != "" || session.ProfileID != saved.ID {
		t.Fatal("save changed live identity or leaked credential")
	}
	if len(a.configWithQuickProfiles().TemporaryServers) != 0 {
		t.Fatal("saved profile remains temporary")
	}
	if issueRequest(t, a, "POST", "/api/quick-connect/"+p.ID+"/save", map[string]string{"name": "duplicate"}).Code != 200 || len(a.store.List().Servers) != 1 {
		t.Fatal("save retry not idempotent")
	}
	reopened, err := OpenStore(a.store.dir)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := reopened.Get(saved.ID); err != nil || p.Name != saved.Name {
		t.Fatal("saved quick connection missing after restart")
	}
}
func TestQuickConnectionOpenTabsPreventExpiry(t *testing.T) {
	for _, mode := range []string{"close-tab", "close-window"} {
		t.Run(mode, func(t *testing.T) {
			a, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]string{"command": "ssh -vvv -L 9180:localhost:80 demo@example.com", "auth": "agent"})
			var p Profile
			if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &p) != nil {
				t.Fatal(response.Body.String())
			}
			a.mu.Lock()
			entry := a.quickProfiles[p.ID]
			entry.created = time.Now().Add(-72 * time.Hour)
			a.quickProfiles[p.ID] = entry
			a.mu.Unlock()
			for _, id := range []string{sourceWindowID, targetWindowID} {
				if _, err := a.RegisterWindowView(WindowViewUpdate{ID: id, QuickProfileIDs: []string{p.ID}}); err != nil {
					t.Fatal(err)
				}
				a.mu.Lock()
				view := a.windowViews[id]
				view.UpdatedAt = time.Now().Add(-windowViewTTL - time.Second)
				a.windowViews[id] = view
				a.mu.Unlock()
			}
			// Missed heartbeats hide windows from transfer targets, not their open tabs.
			if len(a.WindowViews()) != 0 {
				t.Fatal("expired window remained a transfer target")
			}
			triggerCleanup := func() {
				t.Helper()
				response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]string{"command": "other@example.com"})
				if response.Code != 200 {
					t.Fatal(response.Body.String())
				}
			}
			assertRetained := func() {
				t.Helper()
				got, err := a.connectionProfile(p.ID)
				if err != nil || !reflect.DeepEqual(got, entry.Profile) {
					t.Fatalf("open tab lost its latest connection options: %+v, %v", got, err)
				}
			}
			triggerCleanup()
			assertRetained()
			a.ForgetWindowView(sourceWindowID)
			triggerCleanup()
			assertRetained()
			if mode == "close-window" {
				a.ForgetWindowView(targetWindowID)
			} else if _, err := a.RegisterWindowView(WindowViewUpdate{ID: targetWindowID}); err != nil {
				t.Fatal(err)
			}
			triggerCleanup()
			if _, err := a.connectionProfile(p.ID); err == nil {
				t.Fatal("unused expired profile remained after the last tab closed")
			}
			if len(a.store.List().Servers) != 0 {
				t.Fatal("tab retention persisted temporary profiles")
			}
		})
	}
}

func TestQuickConnectionDisconnectedTabReconnectsAfterCleanup(t *testing.T) {
	a, host, port := authenticationFixture(t, &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) { return nil, nil }})
	response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]string{"command": "ssh -p " + strconvI(port) + " demo@" + host})
	var p Profile
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &p) != nil {
		t.Fatal(response.Body.String())
	}
	session, err := a.Connect(context.Background(), p.ID, "synthetic-only")
	if err != nil {
		t.Fatal(err)
	}
	a.disconnect(session.ID)
	if _, err := a.RegisterWindowView(WindowViewUpdate{ID: sourceWindowID, QuickProfileIDs: []string{p.ID}}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	entry := a.quickProfiles[p.ID]
	entry.created = time.Now().Add(-72 * time.Hour)
	a.quickProfiles[p.ID] = entry
	a.mu.Unlock()
	response = issueRequest(t, a, "POST", "/api/quick-connect", map[string]string{"command": "other@example.com"})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	if _, err := a.Connect(context.Background(), p.ID, "synthetic-only"); err != nil {
		t.Fatalf("disconnected open tab could not reconnect: %v", err)
	}
}

func TestQuickConnectionSaveRemembersCredentialsWhenAsked(t *testing.T) {
	a, host, port := authenticationFixture(t, &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) { return nil, nil }})
	response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]any{"command": "ssh -p " + strconvI(port) + " demo@" + host})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	var p Profile
	json.Unmarshal(response.Body.Bytes(), &p)
	if _, err := a.Connect(context.Background(), p.ID, "synthetic-only"); err != nil {
		t.Fatal(err)
	}
	response = issueRequest(t, a, "POST", "/api/quick-connect/"+p.ID+"/save", map[string]any{"name": "Remembered quick", "group": "Quick", "remember": true, "secret": "hunter2"})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	saved, err := a.store.Get(p.ID)
	if err != nil || saved.Secret != "hunter2" {
		t.Fatal("remembered credential not persisted")
	}
	reopened, err := OpenStore(a.store.dir)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := reopened.Get(saved.ID); err != nil || p.Secret != "hunter2" {
		t.Fatal("remembered credential missing after restart")
	}
}
func TestVerboseQuickConnectWritesDiagnosticsImmediately(t *testing.T) {
	a, host, port := authenticationFixture(t, &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) { return nil, nil }})
	response := issueRequest(t, a, "POST", "/api/quick-connect", map[string]any{"command": "ssh -vvv -p " + strconvI(port) + " demo@" + host})
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	var p Profile
	json.Unmarshal(response.Body.Bytes(), &p)
	if p.Verbose != 3 {
		t.Fatalf("verbose level lost in quick-connect response: %s", response.Body.String())
	}
	if _, err := a.Connect(context.Background(), p.ID, "synthetic-only"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.sshDiagnostics.path)
	if err != nil {
		t.Fatalf("verbose diagnostics did not create the log file: %v", err)
	}
	if !strings.Contains(string(data), `"kind":"verbose-handshake"`) || !strings.Contains(string(data), "SSH-2.0-Go") {
		t.Fatalf("verbose handshake diagnostics missing server identity: %s", data)
	}
	if !strings.Contains(string(data), `"kind":"verbose-algorithms"`) || !strings.Contains(string(data), "read-cipher=") {
		t.Fatalf("negotiated algorithms missing from diagnostics: %s", data)
	}
	if issueRequest(t, a, "POST", "/api/quick-connect/"+p.ID+"/save", map[string]any{"name": "Verbose kept?", "group": "Quick", "remember": false}).Code != 200 {
		t.Fatal("quick save failed")
	}
	if saved, err := a.store.Get(p.ID); err != nil || saved.Verbose != 0 {
		t.Fatalf("verbose diagnostics persisted with the saved profile: %+v %v", saved, err)
	}
}
func strconvI(n int) string { data, _ := json.Marshal(n); return string(data) }
func TestClearCompletedTransfersPreservesActiveAndRetryable(t *testing.T) {
	a, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	now := time.Now()
	cancelled := false
	a.transfers = map[string]*Transfer{"done": {ID: "done", Status: "done", FinishedAt: now}, "running": {ID: "running", Status: "uploading", cancel: func() { cancelled = true }}, "failed": {ID: "failed", Status: "failed", FinishedAt: now, Retryable: true}, "queued": {ID: "queued", Status: "queued"}, "cancelled": {ID: "cancelled", Status: "cancelled", FinishedAt: now}}
	w := issueRequest(t, a, "POST", "/api/transfers/clear-completed", nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var data struct {
		IDs []string `json:"ids"`
	}
	json.Unmarshal(w.Body.Bytes(), &data)
	if !reflect.DeepEqual(data.IDs, []string{"done"}) || cancelled || len(a.transfers) != 4 || !a.transfers["failed"].Retryable {
		t.Fatal("bulk clear changed an unfinished/failed transfer")
	}
}
func TestLockedWindowSocketExitPreservesOtherWindow(t *testing.T) {
	a, first, address := newRelayFixture(t)
	one := dialRelayTest(t, address)
	second, err := connectLocalSSHFixture(t, a, first.ProfileID, "")
	if err != nil {
		t.Fatal(err)
	}
	two := dialRelayTest(t, strings.Replace(address, first.ID, second.ID, 1))
	enableTestPassword(t, a, 0)
	if _, err = a.LockNow(); err != nil {
		t.Fatal(err)
	}
	one.ws.Close()
	relayWaitClosed(t, first)
	select {
	case <-second.ctx.Done():
		t.Fatal("closing locked window closed another window")
	default:
	}
	if !a.SecurityLockStatus().Locked {
		t.Fatal("closing a window unlocked application")
	}
	if _, err = a.Unlock(LockProof{"password", "1234"}); err != nil {
		t.Fatal(err)
	}
	two.command(t, "printf 'independent_%s\\n' window_ok", "independent_window_ok")
}
