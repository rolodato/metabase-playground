package main

// auth.go — the generated secrets, and the login that guards everything `mbp serve` answers.
//
// The threat is a request over HTTP from something that cannot read our files: another host, a web page,
// a sandboxed app. A process running as this user reads the secrets (or runs mbp) itself; no login stops that.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var SECRETS = filepath.Join(HOME, "secrets")

// authCookie goes to every *.metabase.localhost host, because mbp answers on several (the dashboard, a stopped
// instance, jwt, mailpit, jaeger, mitm). Caddy strips it from what it forwards to the instances (stripAuthCookie).
const authCookie = "__Secure-mbp"

// secret is secrets/<name>, generated on first use: `token` (this web UI), `api-key` and `password` (the admin API
// key and the test users of config.yml), `jwt` (the SSO signing key), `postgres` (the superuser), `encryption-key` (see encryptionKey). Delete the file to get a new one.
func secret(name string) string {
	path := filepath.Join(SECRETS, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		var raw [16]byte
		must1(rand.Read(raw[:]))
		v := hex.EncodeToString(raw[:])
		if name == "api-key" {
			v = "mb_" + v // the format Metabase requires
		}
		must(os.MkdirAll(SECRETS, 0o700))
		// linked into place whole: `serve` and a command may both be the first to need it, and must agree
		tmp := must1(os.CreateTemp(SECRETS, ".new")) // 0600
		defer os.Remove(tmp.Name())
		must1(tmp.WriteString(v))
		must(tmp.Close())
		if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
			panic(err)
		}
		b, err = os.ReadFile(path)
	}
	must(err)
	v := strings.TrimSpace(string(b))
	if v == "" { // an empty token would let an empty credential in
		fail("%s is empty; delete it to generate a new one", path)
	}
	return v
}

// encryptionKey encrypts the secrets in every app DB. A new one makes the existing app DBs (and their backups)
// unreadable: `mbp reset` them, or run Metabase's rotate-encryption-key on each first.
func encryptionKey() string { return env("MB_ENCRYPTION_SECRET_KEY", secret("encryption-key")) }

func jwtSecret() string { return env("MB_JWT_SHARED_SECRET", secret("jwt")) }

// authorized reports whether r carries the token, as `Authorization: Bearer` (scripts) or the login's cookie.
func authorized(r *http.Request) bool {
	want := []byte(secret("token"))
	got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if c, err := r.Cookie(authCookie); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), want) == 1 {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(got), want) == 1
}

// webUnauthorized answers a request without the token.
func webUnauthorized(w http.ResponseWriter, r *http.Request) {
	host, _, _ := strings.Cut(r.Host, ":")
	switch {
	case r.Method == "GET" && r.URL.Path == "/" && (host == "localhost" || host == "127.0.0.1"):
		// The cookie is never set on http://localhost: cookies ignore the port, so every other local server would get it.
		w.Header().Set("Location", "https://"+uiHost()+"/")
		w.WriteHeader(302)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		webSendJSON(w, 401, map[string]string{"error": "mbp: no token; send Authorization: Bearer <" + filepath.Join(SECRETS, "token") + ">"})
	default:
		webSend(w, 401, webErrHTML("Not logged in to mbp", "Run <code>mbp ui</code> in a terminal and open the URL it prints (or <code>mbp ui --open</code>)."), "text/html; charset=utf-8")
	}
}

// One-time codes for /login, so the token itself is never in a URL (browser history, `ps`).
var (
	loginMu    sync.Mutex
	loginCodes = map[string]time.Time{} // code -> expiry
)

func newLoginCode() string {
	code := rand.Text()
	loginMu.Lock()
	defer loginMu.Unlock()
	for c, exp := range loginCodes {
		if time.Now().After(exp) {
			delete(loginCodes, c)
		}
	}
	loginCodes[code] = time.Now().Add(time.Minute)
	return code
}

func useLoginCode(code string) bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	exp, ok := loginCodes[code]
	delete(loginCodes, code)
	return ok && time.Now().Before(exp)
}

// webLogin is GET /login?code=...: it trades the code of `mbp ui` for the cookie.
func webLogin(w http.ResponseWriter, r *http.Request) {
	if useLoginCode(r.URL.Query().Get("code")) {
		http.SetCookie(w, &http.Cookie{Name: authCookie, Value: secret("token"), Domain: DOMAIN, Path: "/",
			MaxAge: 400 * 86400, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	} else if !authorized(r) {
		webUnauthorized(w, r)
		return
	}
	w.Header().Set("Location", "/")
	w.WriteHeader(302)
}

// webLogout is GET /logout: it removes the cookie from this browser. The token itself stays valid.
func webLogout(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: authCookie, Domain: DOMAIN, Path: "/", // the browser matches on these three
		MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Location", "/")
	w.WriteHeader(302)
}

// uiLoginURL asks the running `mbp serve` for a login link, valid once and for a minute.
func uiLoginURL() string {
	var out struct{ Code string }
	must(json.Unmarshal(httpReq("POST", fmt.Sprintf("http://127.0.0.1:%d/api/login", UI_PORT), nil,
		map[string]string{"Authorization": "Bearer " + secret("token")}, 0), &out))
	return "https://" + uiHost() + "/login?code=" + out.Code
}

// basicAuthFile is the password file of mailpit and Jaeger, so that their ports cannot be used around authProxies.
func basicAuthFile() string {
	path := filepath.Join(SECRETS, "basic-auth")
	line := "mbp:" + secret("token") + "\n"
	if b, _ := os.ReadFile(path); string(b) != line { // no needless rewrite: a service that starts may be reading it
		must(os.WriteFile(path, []byte(line), 0o600))
	}
	return path
}

// authProxies serve <label>.metabase.localhost to a request that has our token.
var authProxies = map[string]*httputil.ReverseProxy{"mailpit": authProxy(MAIL_WEB), "jaeger": authProxy(JAEGER_UI), "mitm": mitmProxy()}

func authProxy(port int) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(&url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)})
		p.Out.Host = p.In.Host // mailpit compares it with Origin on its websocket
		p.Out.Header.Del("Cookie")
		p.Out.SetBasicAuth("mbp", secret("token"))
	}}
}

// selftestAuth drives the real handler: nothing but the token, or a code it handed out, gets in.
func selftestAuth() {
	h := webServer().Handler
	do := func(method, target string, hdr map[string]string) *http.Response {
		r := must1(http.NewRequest(method, target, nil))
		r.RequestURI = r.URL.RequestURI()
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := &selftestWriter{h: http.Header{}, code: 200}
		h.ServeHTTP(w, r)
		return &http.Response{StatusCode: w.code, Header: w.h}
	}
	tok := secret("token")
	ui, bearer := "https://"+DOMAIN, map[string]string{"Authorization": "Bearer " + tok}
	for _, t := range []struct {
		method, url string
		hdr         map[string]string
		want        int
	}{
		{"GET", ui + "/", nil, 401},
		{"GET", ui + "/", map[string]string{"Authorization": "Bearer "}, 401},
		{"GET", ui + "/", map[string]string{"Cookie": authCookie + "="}, 401},
		{"GET", ui + "/", map[string]string{"Authorization": "Bearer " + tok + "x"}, 401},
		{"GET", ui + "/", bearer, 200},
		{"GET", ui + "/", map[string]string{"Cookie": authCookie + "=" + tok}, 200},
		{"GET", ui + "/api/state", nil, 401},
		{"GET", "http://evil.example/api/state", nil, 401},
		{"GET", ui + "/traces", nil, 401},
		{"GET", ui + "/traces/1", nil, 401},
		{"POST", ui + "/api/stop/1", nil, 401},
		{"POST", ui + "/api/login", nil, 401},
		{"POST", ui + "/api/purge-traces", nil, 401},
		{"POST", ui + "/api/no-such/1", bearer, 404},
		{"POST", ui + "/api/no-such/1", map[string]string{"Cookie": authCookie + "=" + tok, "Origin": "https://1." + DOMAIN}, 403}, // an instance's page
		{"POST", "https://1." + DOMAIN + "/__mbp/create", nil, 401},
		{"POST", "https://1." + DOMAIN + "/__mbp/start", nil, 401},
		{"GET", "https://mailpit." + DOMAIN + "/", nil, 401},
		{"GET", "https://jaeger." + DOMAIN + "/", nil, 401},
		{"GET", "https://mitm." + DOMAIN + "/", nil, 401},
		{"POST", ui + "/api/mitm/1", nil, 401},
		{"GET", "https://jwt." + DOMAIN + "/?metabase_url=https://1." + DOMAIN + "&user=admin@example.com", nil, 401},
		{"GET", "https://jwt." + DOMAIN + "/?metabase_url=https://1." + DOMAIN + "&user=admin@example.com", bearer, 302},
		{"GET", ui + "/login?code=nope", nil, 401},
		{"GET", ui + "/login", nil, 401},
	} {
		if got := do(t.method, t.url, t.hdr).StatusCode; got != t.want {
			fail("auth: %s %s = %d, want %d", t.method, t.url, got, t.want)
		}
	}
	code := newLoginCode()
	if r := do("GET", ui+"/login?code="+code, nil); r.StatusCode != 302 || !strings.Contains(r.Header.Get("Set-Cookie"), tok) {
		fail("auth: a fresh login code was refused")
	}
	if do("GET", ui+"/login?code="+code, nil).StatusCode != 401 {
		fail("auth: a login code worked twice")
	}
	if c := do("GET", ui+"/logout", nil).Header.Get("Set-Cookie"); !strings.HasPrefix(c, authCookie+"=;") || !strings.Contains(c, "Domain="+DOMAIN) || !strings.Contains(c, "Max-Age=0") {
		fail("auth: /logout does not clear the cookie: %q", c)
	}
}

type selftestWriter struct {
	h    http.Header
	code int
}

func (w *selftestWriter) Header() http.Header         { return w.h }
func (w *selftestWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *selftestWriter) WriteHeader(c int)           { w.code = c }
