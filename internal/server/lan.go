package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CAOShurong/coldshelf/web"
)

// LAN mode (docs/LAN.md). Without EnableLAN the server is loopback-only and
// none of this code runs.

const (
	minTokenBytes   = 32
	sessionCookie   = "__Host-coldshelf_session"
	sessionLifetime = 12 * time.Hour
	freeFailures    = 3               // typos before the backoff starts
	maxBackoff      = 5 * time.Minute // longest wait between attempts
	failureMemory   = time.Hour       // a quiet hour forgets an address
	maxFailureKeys  = 4096            // hard cap on tracked clients
	sweepEvery      = time.Minute     // expiry sweep interval
	overflowKey     = "*"             // shared bucket once the tracker is full
)

// LANConfig turns on authenticated LAN mode.
type LANConfig struct {
	Token        string      // hex secret from the token file (>= 32 bytes)
	AllowedHosts []string    // Host/Origin names accepted besides loopback
	AllowWrites  bool        // let LAN clients use mutating routes
	TLS          *tls.Config // required: LAN mode never serves plain HTTP
}

type lanGate struct {
	allowWrites bool
	tokenSum    [32]byte
	sessionKey  []byte
	now         func() time.Time

	mu        sync.Mutex
	failures  map[string]*authFailure
	lastSweep time.Time
	revoked   map[string]time.Time // session nonce -> expiry
}

type authFailure struct {
	count int
	last  time.Time
	until time.Time
}

// EnableLAN switches the server to LAN mode: TLS listener, any listen
// address, token or session cookie required for every request that does
// not come from loopback, and read-only LAN access unless AllowWrites.
func (s *Server) EnableLAN(cfg LANConfig) error {
	if err := validateToken(cfg.Token); err != nil {
		return err
	}
	if cfg.TLS == nil {
		return errors.New("LAN mode requires TLS")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	gate := &lanGate{
		allowWrites: cfg.AllowWrites,
		tokenSum:    sha256.Sum256([]byte(cfg.Token)),
		sessionKey:  key,
		now:         time.Now,
		failures:    map[string]*authFailure{},
		revoked:     map[string]time.Time{},
	}
	allowed := map[string]bool{}
	for _, host := range cfg.AllowedHosts {
		allowed[normalizeHost(host)] = true
	}
	s.lan = gate
	s.tlsConfig = cfg.TLS
	s.handler = securityMiddleware(gate.wrap(s.mux), allowed)
	return nil
}

// --- token file ---

func validateToken(token string) error {
	raw, err := hex.DecodeString(token)
	if err != nil || len(raw) < minTokenBytes {
		return fmt.Errorf("the token must be at least %d random bytes written as hex (coldshelf token new)", minTokenBytes)
	}
	return nil
}

// ReadTokenFile loads a LAN token. On Unix the file must not be readable or
// writable by group or others.
func ReadTokenFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("token file %s is not a regular file", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("token file %s is accessible by other users (mode %04o); run chmod 600 on it", path, info.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(file, 4096))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if err := validateToken(token); err != nil {
		return "", fmt.Errorf("token file %s: %w", path, err)
	}
	return token, nil
}

// WriteTokenFile creates a new token file with mode 0600. It never replaces
// an existing file.
func WriteTokenFile(path string) error {
	raw := make([]byte, minTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(hex.EncodeToString(raw) + "\n")
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path) // created above with O_EXCL: ours, and incomplete
	}
	return err
}

// --- TLS ---

// SelfSignedTLS makes an in-memory certificate for the given host names and
// IPs (loopback is always included) and returns its SHA-256 fingerprint.
func SelfSignedTLS(hosts []string) (*tls.Config, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ColdShelf LAN"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if host != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, Fingerprint(der), nil
}

// LoadTLS reads a certificate and key pair and returns its fingerprint.
func LoadTLS(certFile, keyFile string) (*tls.Config, string, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, "", err
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, Fingerprint(cert.Certificate[0]), nil
}

// Fingerprint formats the SHA-256 of a DER certificate the way browsers show it.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// --- request gate ---

type accessKey struct{}

// access describes how a request reached the API, for /api/health.
type access struct {
	Remote   bool `json:"remote"`
	Session  bool `json:"session"`
	ReadOnly bool `json:"read_only"`
}

func normalizeHost(host string) string {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

func isLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

func requestHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		return r.Host
	}
	return host
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// isLocalRequest: the connection comes from loopback AND names a loopback
// host. Anything else (a LAN peer, or a local proxy forwarding a LAN name)
// must authenticate.
func isLocalRequest(r *http.Request) bool {
	ip := net.ParseIP(remoteIP(r))
	return ip != nil && ip.IsLoopback() && isLoopbackHost(requestHost(r))
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// publicAssets are served before login so the login page can be styled.
var publicAssets = map[string]bool{"/styles.css": true, "/mark.svg": true}

func (g *lanGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			g.login(w, r)
			return
		case "/logout":
			g.logout(w, r)
			return
		}
		if isLocalRequest(r) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), accessKey{}, access{})))
			return
		}
		info := access{Remote: true, ReadOnly: !g.allowWrites}
		if header := r.Header.Get("Authorization"); header != "" {
			token, ok := strings.CutPrefix(header, "Bearer ")
			if !ok {
				unauthorized(w, "use Authorization: Bearer <token>")
				return
			}
			if !g.checkToken(w, r, token) {
				return
			}
		} else if g.validSession(r) {
			info.Session = true
		} else if publicAssets[r.URL.Path] && safeMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		} else if strings.HasPrefix(r.URL.Path, "/api/") || !safeMethod(r.Method) {
			unauthorized(w, "authentication required")
			return
		} else {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if info.ReadOnly && !safeMethod(r.Method) {
			writeError(w, http.StatusForbidden, errors.New("read-only over the LAN; the server was started without --lan-allow-writes"))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), accessKey{}, info)))
	})
}

func unauthorized(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="coldshelf"`)
	writeError(w, http.StatusUnauthorized, errors.New(message))
}

// checkToken compares a presented token in constant time, with per-IP
// backoff. It writes the error response itself and returns false on failure.
func (g *lanGate) checkToken(w http.ResponseWriter, r *http.Request, token string) bool {
	ip := remoteIP(r)
	if wait := g.blocked(ip); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		writeError(w, http.StatusTooManyRequests, fmt.Errorf("too many failed attempts; retry in %s", wait.Round(time.Second)))
		return false
	}
	if !g.tokenMatches(token) {
		g.fail(ip)
		unauthorized(w, "invalid token")
		return false
	}
	g.succeed(ip)
	return true
}

func (g *lanGate) tokenMatches(token string) bool {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return subtle.ConstantTimeCompare(sum[:], g.tokenSum[:]) == 1
}

// failureKey groups clients: IPv4 by address, IPv6 by /64 (any address of an
// on-link prefix is free for an attacker, so the prefix is the identity).
func failureKey(ip string) string {
	if a := net.ParseIP(ip); a != nil && a.To4() == nil {
		return a.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip
}

func (g *lanGate) blocked(ip string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := failureKey(ip)
	for _, k := range [...]string{key, overflowKey} {
		if f := g.failures[k]; f != nil {
			if wait := f.until.Sub(g.now()); wait > 0 {
				return wait
			}
		}
	}
	return 0
}

func (g *lanGate) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if now.Sub(g.lastSweep) >= sweepEvery {
		g.lastSweep = now
		for key, f := range g.failures {
			if now.Sub(f.last) > failureMemory {
				delete(g.failures, key)
			}
		}
	}
	key := failureKey(ip)
	f := g.failures[key]
	if f == nil || now.Sub(f.last) > failureMemory {
		if f == nil && len(g.failures) >= maxFailureKeys-1 { // -1 leaves room for overflowKey
			// ponytail: full tracker pools new clients into one shared bucket
			// (fails closed for strangers); per-client LRU if that ever bites.
			key = overflowKey
			f = g.failures[key]
		}
		if f == nil || now.Sub(f.last) > failureMemory {
			f = &authFailure{}
			g.failures[key] = f
		}
	}
	f.count++
	f.last = now
	if f.count > freeFailures {
		wait := time.Second << min(f.count-freeFailures-1, 9)
		f.until = now.Add(min(wait, maxBackoff))
	}
}

func (g *lanGate) succeed(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.failures, failureKey(ip))
}

// --- session cookie: "<expiry unix>.<nonce hex>.<hmac hex>" ---

func (g *lanGate) mac(expiry, nonce string) string {
	h := hmac.New(sha256.New, g.sessionKey)
	h.Write([]byte(expiry + "." + nonce))
	return hex.EncodeToString(h.Sum(nil))
}

func (g *lanGate) newSession() (*http.Cookie, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	expires := g.now().Add(sessionLifetime)
	expiry := strconv.FormatInt(expires.Unix(), 10)
	nonce := hex.EncodeToString(raw)
	return &http.Cookie{
		Name: sessionCookie, Value: expiry + "." + nonce + "." + g.mac(expiry, nonce),
		Path: "/", Expires: expires, MaxAge: int(sessionLifetime / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	}, nil
}

// session returns the nonce of a valid, unexpired, unrevoked session cookie.
func (g *lanGate) session(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(g.mac(parts[0], parts[1]))) {
		return "", false
	}
	expiry, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || g.now().Unix() >= expiry {
		return "", false
	}
	g.mu.Lock()
	_, revoked := g.revoked[parts[1]]
	g.mu.Unlock()
	return parts[1], !revoked
}

func (g *lanGate) validSession(r *http.Request) bool {
	_, ok := g.session(r)
	return ok
}

var loginPage = template.Must(template.New("login").Parse(web.LoginPage))

// loginText is the login page wording, in English or Spanish.
type loginText struct {
	Lang, Title, Tagline, Mode, ModeNote, Heading, CopyBefore, CopyAfter, Label, Button string
	tooMany, noMatch, noSession                                                         string
}

var loginTexts = map[bool]loginText{
	false: {
		Lang: "en", Title: "Sign in", Tagline: "Offline drive catalog", Mode: "LAN mode", ModeNote: "TLS · access token required",
		Heading: "The shelf is locked.", CopyBefore: "This catalog is shared on your network. Paste the token from the file passed to",
		CopyAfter: "on the machine running ColdShelf.", Label: "Access token", Button: "Unlock",
		tooMany: "Too many failed attempts. Try again in %s.", noMatch: "That token does not match. Check the token file on the ColdShelf machine.",
		noSession: "Could not start a session.",
	},
	true: {
		Lang: "es", Title: "Iniciar sesión", Tagline: "Catálogo de discos sin conexión", Mode: "Modo LAN", ModeNote: "TLS · se necesita un token de acceso",
		Heading: "La estantería está cerrada.", CopyBefore: "Este catálogo se comparte en tu red. Pega el token del archivo indicado con",
		CopyAfter: "en el equipo donde se ejecuta ColdShelf.", Label: "Token de acceso", Button: "Desbloquear",
		tooMany: "Demasiados intentos fallidos. Vuelve a intentarlo en %s.", noMatch: "Ese token no coincide. Revisa el archivo del token en el equipo de ColdShelf.",
		noSession: "No se pudo iniciar la sesión.",
	},
}

// spanish reports whether the browser prefers Spanish, like app.js does
// with navigator.language.
// ponytail: only the first Accept-Language tag counts, q-values are ignored.
func spanish(r *http.Request) bool {
	first, _, _ := strings.Cut(r.Header.Get("Accept-Language"), ",")
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(first)), "es")
}

func renderLogin(w http.ResponseWriter, text loginText, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// With no-referrer, browsers send "Origin: null" on a form post, which
	// the Origin check refuses. same-origin still sends nothing elsewhere.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)
	_ = loginPage.Execute(w, struct {
		loginText
		Error string
	}{text, message})
}

func (g *lanGate) login(w http.ResponseWriter, r *http.Request) {
	text := loginTexts[spanish(r)]
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if isLocalRequest(r) || g.validSession(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		renderLogin(w, text, http.StatusOK, "")
	case http.MethodPost:
		ip := remoteIP(r)
		if wait := g.blocked(ip); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
			renderLogin(w, text, http.StatusTooManyRequests, fmt.Sprintf(text.tooMany, wait.Round(time.Second)))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil || !g.tokenMatches(r.PostForm.Get("token")) {
			g.fail(ip)
			renderLogin(w, text, http.StatusUnauthorized, text.noMatch)
			return
		}
		g.succeed(ip)
		cookie, err := g.newSession()
		if err != nil {
			renderLogin(w, text, http.StatusInternalServerError, text.noSession)
			return
		}
		http.SetCookie(w, cookie)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
	}
}

func (g *lanGate) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if nonce, ok := g.session(r); ok {
		g.mu.Lock()
		now := g.now()
		for key, expires := range g.revoked {
			if now.After(expires) {
				delete(g.revoked, key)
			}
		}
		g.revoked[nonce] = now.Add(sessionLifetime)
		g.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
