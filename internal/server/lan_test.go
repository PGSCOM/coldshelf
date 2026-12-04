package server

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CAOShurong/coldshelf/internal/catalog"
)

const testToken = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type lanFixture struct {
	t     *testing.T
	srv   *Server
	clock time.Time
}

func newLANFixture(t *testing.T, allowWrites bool) *lanFixture {
	t.Helper()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	srv, err := New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, _, err := SelfSignedTLS([]string{"nas.lan"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.EnableLAN(LANConfig{Token: testToken, AllowedHosts: []string{"NAS.lan", "192.168.1.10"}, AllowWrites: allowWrites, TLS: tlsConfig}); err != nil {
		t.Fatal(err)
	}
	f := &lanFixture{t: t, srv: srv, clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	srv.lan.now = func() time.Time { return f.clock }
	return f
}

// do sends a request from a LAN peer (192.168.1.20) to https://nas.lan.
func (f *lanFixture) do(method, target string, edit func(*http.Request)) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(method, "https://nas.lan:4877"+target, nil)
	request.RemoteAddr = "192.168.1.20:50000"
	if edit != nil {
		edit(request)
	}
	response := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(response, request)
	return response
}

func bearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func loginForm(token string) func(*http.Request) {
	return func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(url.Values{"token": {token}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
}

func TestLANRequiresAuthentication(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)

	if r := f.do("GET", "/api/health", nil); r.Code != http.StatusUnauthorized || !strings.HasPrefix(r.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("no token: %d %v", r.Code, r.Header())
	}
	if r := f.do("GET", "/", nil); r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/login" {
		t.Fatalf("browser without session: %d %q", r.Code, r.Header().Get("Location"))
	}
	if r := f.do("GET", "/login", nil); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `name="token"`) || r.Header().Get("Content-Security-Policy") == "" || r.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("login page: %d %v %s", r.Code, r.Header(), r.Body)
	}
	if r := f.do("GET", "/styles.css", nil); r.Code != http.StatusOK {
		t.Fatalf("login stylesheet: %d", r.Code)
	}
	if r := f.do("GET", "/app.js", nil); r.Code != http.StatusSeeOther {
		t.Fatalf("app.js must need a session: %d", r.Code)
	}
	if r := f.do("GET", "/api/drives", bearer(strings.Repeat("0", 64))); r.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", r.Code)
	}
	if r := f.do("GET", "/api/drives", func(r *http.Request) { r.Header.Set("Authorization", "Basic "+testToken) }); r.Code != http.StatusUnauthorized {
		t.Fatalf("non-bearer scheme: %d", r.Code)
	}
	r := f.do("GET", "/api/health", bearer(testToken))
	if r.Code != http.StatusOK {
		t.Fatalf("right token: %d %s", r.Code, r.Body)
	}
	var health struct{ LAN access }
	if err := json.Unmarshal(r.Body.Bytes(), &health); err != nil || !health.LAN.Remote || !health.LAN.ReadOnly || health.LAN.Session {
		t.Fatalf("health access: %s (%v)", r.Body, err)
	}
	// A loopback connection naming the LAN host (a local proxy) is remote.
	if r := f.do("GET", "/api/health", func(r *http.Request) { r.RemoteAddr = "127.0.0.1:40000" }); r.Code != http.StatusUnauthorized {
		t.Fatalf("loopback peer with LAN Host: %d", r.Code)
	}
}

func TestLANLoopbackUnchanged(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	local := func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:40000"
		r.Host = "localhost:4877"
	}
	r := f.do("GET", "/api/health", local)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"remote":false`) {
		t.Fatalf("local health: %d %s", r.Code, r.Body)
	}
	// Writes reach the handler (400 for the bad body, not 403).
	r = f.do("POST", "/api/scans", func(r *http.Request) { local(r); r.Header.Set("Content-Type", "application/json") })
	if r.Code != http.StatusBadRequest {
		t.Fatalf("local write: %d %s", r.Code, r.Body)
	}
}

func TestLANReadOnlyUnlessAllowed(t *testing.T) {
	t.Parallel()
	writes := []struct{ method, path string }{
		{"POST", "/api/scans"},
		{"POST", "/api/drives/x/verifications"},
		{"POST", "/api/jobs/x/cancel"},
		{"PATCH", "/api/drives/x"},
		{"PUT", "/api/drives/x"},
		{"DELETE", "/api/drives/x"},
	}
	readOnly := newLANFixture(t, false)
	for _, w := range writes {
		r := readOnly.do(w.method, w.path, bearer(testToken))
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "read-only") {
			t.Fatalf("%s %s read-only: %d %s", w.method, w.path, r.Code, r.Body)
		}
	}
	if r := readOnly.do("POST", "/api/scans", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated write: %d", r.Code)
	}
	writable := newLANFixture(t, true)
	r := writable.do("POST", "/api/scans", func(r *http.Request) {
		bearer(testToken)(r)
		r.Header.Set("Content-Type", "application/json")
	})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("write with --lan-allow-writes: %d %s", r.Code, r.Body)
	}
}

func TestLANSessionCookie(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	if r := f.do("POST", "/login", loginForm("nope")); r.Code != http.StatusUnauthorized || len(r.Result().Cookies()) != 0 || !strings.Contains(r.Body.String(), "does not match") {
		t.Fatalf("bad login: %d %v", r.Code, r.Result().Cookies())
	}
	r := f.do("POST", "/login", loginForm(testToken))
	cookies := r.Result().Cookies()
	if r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/" || len(cookies) != 1 {
		t.Fatalf("login: %d %v", r.Code, cookies)
	}
	cookie := cookies[0]
	if cookie.Name != "__Host-coldshelf_session" || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" {
		t.Fatalf("cookie attributes: %+v", cookie)
	}
	withCookie := func(c *http.Cookie) func(*http.Request) {
		return func(r *http.Request) { r.AddCookie(c) }
	}
	if r := f.do("GET", "/api/health", withCookie(cookie)); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"session":true`) {
		t.Fatalf("session request: %d %s", r.Code, r.Body)
	}
	if r := f.do("GET", "/login", withCookie(cookie)); r.Code != http.StatusSeeOther {
		t.Fatalf("login page with session should redirect: %d", r.Code)
	}
	if r := f.do("POST", "/api/scans", withCookie(cookie)); r.Code != http.StatusForbidden {
		t.Fatalf("session write: %d", r.Code)
	}
	tampered := *cookie
	tampered.Value = strings.Replace(cookie.Value, cookie.Value[:1], "9", 1) // later expiry, same MAC
	if r := f.do("GET", "/api/health", withCookie(&tampered)); r.Code != http.StatusUnauthorized {
		t.Fatalf("tampered cookie: %d", r.Code)
	}

	f.clock = f.clock.Add(sessionLifetime + time.Minute)
	if r := f.do("GET", "/api/health", withCookie(cookie)); r.Code != http.StatusUnauthorized {
		t.Fatalf("expired cookie: %d", r.Code)
	}

	r = f.do("POST", "/login", loginForm(testToken))
	fresh := r.Result().Cookies()[0]
	if r := f.do("GET", "/logout", withCookie(fresh)); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout: %d", r.Code)
	}
	r = f.do("POST", "/logout", withCookie(fresh))
	if r.Code != http.StatusSeeOther || r.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatalf("logout: %d %v", r.Code, r.Result().Cookies())
	}
	if r := f.do("GET", "/api/health", withCookie(fresh)); r.Code != http.StatusUnauthorized {
		t.Fatalf("cookie after logout: %d", r.Code)
	}
}

func TestLANHostAndOrigin(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	tests := []struct {
		name   string
		edit   func(*http.Request)
		status int
	}{
		{"allowed name, any case", func(r *http.Request) { r.Host = "Nas.Lan:4877" }, http.StatusOK},
		{"allowed IP", func(r *http.Request) { r.Host = "192.168.1.10:4877" }, http.StatusOK},
		{"unknown host", func(r *http.Request) { r.Host = "evil.example" }, http.StatusForbidden},
		{"unlisted IP", func(r *http.Request) { r.Host = "192.168.1.11:4877" }, http.StatusForbidden},
		{"allowed origin", func(r *http.Request) { r.Header.Set("Origin", "https://nas.lan:4877") }, http.StatusOK},
		{"origin on another port", func(r *http.Request) { r.Header.Set("Origin", "https://nas.lan:8443") }, http.StatusForbidden},
		{"origin with another scheme", func(r *http.Request) { r.Header.Set("Origin", "http://nas.lan:4877") }, http.StatusForbidden},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
	}
	for _, tt := range tests {
		r := f.do("GET", "/api/health", func(r *http.Request) { bearer(testToken)(r); tt.edit(r) })
		if r.Code != tt.status {
			t.Errorf("%s: want %d, got %d %s", tt.name, tt.status, r.Code, r.Body)
		}
	}
	// A cross-site login post is refused before the token is checked.
	if r := f.do("POST", "/login", func(r *http.Request) { loginForm(testToken)(r); r.Header.Set("Origin", "https://evil.example") }); r.Code != http.StatusForbidden {
		t.Fatalf("cross-site login: %d", r.Code)
	}
}

func TestLANBackoff(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	wrong := bearer(strings.Repeat("f", 64))
	for i := 0; i < freeFailures+1; i++ {
		if r := f.do("GET", "/api/health", wrong); r.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i+1, r.Code)
		}
	}
	r := f.do("GET", "/api/health", bearer(testToken))
	if r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") != "1" {
		t.Fatalf("during backoff even the right token waits: %d %q", r.Code, r.Header().Get("Retry-After"))
	}
	if r := f.do("POST", "/login", loginForm(testToken)); r.Code != http.StatusTooManyRequests {
		t.Fatalf("login during backoff: %d", r.Code)
	}
	// Another address is not affected.
	if r := f.do("GET", "/api/health", func(r *http.Request) { bearer(testToken)(r); r.RemoteAddr = "192.168.1.21:1" }); r.Code != http.StatusOK {
		t.Fatalf("other IP: %d", r.Code)
	}
	f.clock = f.clock.Add(time.Second)
	if r := f.do("GET", "/api/health", wrong); r.Code != http.StatusUnauthorized {
		t.Fatalf("after wait: %d", r.Code)
	}
	if r := f.do("GET", "/api/health", bearer(testToken)); r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") != "2" {
		t.Fatalf("backoff doubles: %d %q", r.Code, r.Header().Get("Retry-After"))
	}
	f.clock = f.clock.Add(2 * time.Second)
	if r := f.do("GET", "/api/health", bearer(testToken)); r.Code != http.StatusOK {
		t.Fatalf("right token after backoff: %d", r.Code)
	}
	if r := f.do("GET", "/api/health", wrong); r.Code != http.StatusUnauthorized {
		t.Fatalf("success resets the count: %d", r.Code)
	}
	if r := f.do("GET", "/api/health", bearer(testToken)); r.Code != http.StatusOK {
		t.Fatalf("one failure after reset must not block: %d", r.Code)
	}
}

func TestEnableLANValidation(t *testing.T) {
	t.Parallel()
	db, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := New(db, "test")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, _, err := SelfSignedTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.EnableLAN(LANConfig{Token: "short", TLS: tlsConfig}); err == nil {
		t.Fatal("short token accepted")
	}
	if err := srv.EnableLAN(LANConfig{Token: testToken}); err == nil {
		t.Fatal("LAN without TLS accepted")
	}
	if err := srv.ListenAndServe(t.Context(), "0.0.0.0:0"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("0.0.0.0 without LAN: %v", err)
	}
}

func TestSelfSignedTLSNamesHosts(t *testing.T) {
	t.Parallel()
	config, fingerprint, err := SelfSignedTLS([]string{"nas.lan", "192.168.1.10"})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(config.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"nas.lan", "192.168.1.10", "localhost", "127.0.0.1"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
	if fingerprint != Fingerprint(cert.Raw) || len(fingerprint) != 95 {
		t.Fatalf("fingerprint %q", fingerprint)
	}
}

func TestTokenFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	if err := WriteTokenFile(path); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTokenFile(path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second write: %v", err)
	}
	if again, _ := os.ReadFile(path); string(again) != string(first) {
		t.Fatal("existing token file was changed")
	}
	token, err := ReadTokenFile(path)
	if err != nil || token != strings.TrimSpace(string(first)) || len(token) != 64 {
		t.Fatalf("read: %q %v", token, err)
	}
	short := filepath.Join(t.TempDir(), "short")
	if err := os.WriteFile(short, []byte("abcd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTokenFile(short); err == nil {
		t.Fatal("short token accepted")
	}
	if runtime.GOOS == "windows" {
		return
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %v", info.Mode().Perm())
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTokenFile(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("group-readable token accepted: %v", err)
	}
}

func TestLANFailureTrackerBounded(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	wrong := strings.Repeat("f", 64)
	from := func(addr string) *httptest.ResponseRecorder {
		return f.do("GET", "/api/health", func(r *http.Request) { bearer(wrong)(r); r.RemoteAddr = addr })
	}
	// Addresses of one IPv6 /64 share a record.
	for i := 0; i < 5; i++ {
		from(fmt.Sprintf("[fd00:1:2:3::%x]:1", i+1))
	}
	if n := len(f.srv.lan.failures); n != 1 {
		t.Fatalf("one /64 must be one record, got %d", n)
	}
	if r := from("[fd00:1:2:3:aaaa::9]:1"); r.Code != http.StatusTooManyRequests {
		t.Fatalf("same /64 shares the backoff: %d", r.Code)
	}
	if r := from("[fd00:1:2:4::1]:1"); r.Code != http.StatusUnauthorized {
		t.Fatalf("another /64 is independent: %d", r.Code)
	}
	// Many distinct clients never grow the map past the cap.
	for i := 0; i < maxFailureKeys+500; i++ {
		from(fmt.Sprintf("[fd00:%x::1]:1", i+0x100))
	}
	if n := len(f.srv.lan.failures); n > maxFailureKeys {
		t.Fatalf("tracker grew to %d, cap %d", n, maxFailureKeys)
	}
	// Overflowed strangers share one backoff; an hour later everything expires.
	for i := 0; i < freeFailures+1; i++ {
		from("203.0.113.9:1")
	}
	if r := f.do("GET", "/api/health", func(r *http.Request) { bearer(testToken)(r); r.RemoteAddr = "203.0.113.77:1" }); r.Code != http.StatusTooManyRequests {
		t.Fatalf("full tracker fails closed for new clients: %d", r.Code)
	}
	f.clock = f.clock.Add(failureMemory + time.Hour)
	from("203.0.113.10:1")
	if n := len(f.srv.lan.failures); n != 1 {
		t.Fatalf("expired records not swept, %d left", n)
	}
}

func TestLANLoginSpeaksTheBrowserLanguage(t *testing.T) {
	t.Parallel()
	f := newLANFixture(t, false)
	spanish := func(r *http.Request) { r.Header.Set("Accept-Language", "es-ES,es;q=0.9,en;q=0.8") }
	if r := f.do("GET", "/login", spanish); !strings.Contains(r.Body.String(), `lang="es"`) || !strings.Contains(r.Body.String(), "Token de acceso") {
		t.Fatalf("Spanish login page: %s", r.Body)
	}
	bad := func(r *http.Request) { loginForm("nope")(r); spanish(r) }
	if r := f.do("POST", "/login", bad); r.Code != http.StatusUnauthorized || !strings.Contains(r.Body.String(), "no coincide") {
		t.Fatalf("Spanish login error: %d %s", r.Code, r.Body)
	}
	if r := f.do("GET", "/login", nil); !strings.Contains(r.Body.String(), `lang="en"`) || !strings.Contains(r.Body.String(), "Access token") {
		t.Fatalf("English login page: %s", r.Body)
	}
}
