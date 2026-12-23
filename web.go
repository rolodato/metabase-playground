// web.go — lifecycle (down/ui) and the mbp web UI + proxy server.

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- lifecycle ---------------------------------------------------------------------

func downAll() {
	for _, i := range instancesList() {
		stopInstance(i.Name)
	}
	mailpitStop()
	jaegerStop()
	mitmStop()
	pgStop()
	uiStop()
	caddyStop()
	os.Remove(HTTPS_PORT_FILE) // nothing runs that still has the old port: try 443 again next time
	logf("All native services stopped")
}

func uiEnsure() {
	if portInUse(UI_PORT) {
		return
	}
	logf("Starting mbp web UI (http://localhost:%d)", UI_PORT)
	spawn([]string{webExe(), "serve"}, MBP_LOG, filepath.Join(HOME, "mbp-ui.pid"), nil, "")
	for i := 0; i < 50; i++ {
		if portInUse(UI_PORT) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func uiStop() {
	if pid := readPid(filepath.Join(HOME, "mbp-ui.pid")); pid != 0 {
		killTree(pid) // the pid is `go run`, which does not pass a signal on to the server it started
	}
	killPidfile(filepath.Join(HOME, "mbp-ui.pid"), 0)
	for i := 0; i < 50 && portInUse(UI_PORT); i++ {
		time.Sleep(100 * time.Millisecond)
	}
}

// --- web UI ------------------------------------------------------------------------

// webJobRec is one entry of JOBS: a background action started by the dashboard.
type webJobRec struct {
	ID      string
	Label   string
	Status  string
	Error   string
	Started float64
	Ended   float64
}

// JOBS is read by the request goroutines and written by the job goroutines, so it needs a lock.
var (
	jobsMu sync.Mutex
	JOBS   []*webJobRec
)

func jobRunning(label string) bool {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	for _, j := range JOBS {
		if j.Label == label && j.Status == "running" {
			return true
		}
	}
	return false
}

// webJob is run_job: it starts fn in the background and hands back the record, whose
// id the HTTP handlers answer with. runJob is the fire-and-forget form.
func webJob(label string, fn func()) *webJobRec {
	var b [4]byte
	must1(rand.Read(b[:]))
	job := &webJobRec{ID: hex.EncodeToString(b[:]), Label: label, Status: "running", Started: webNow()}
	jobsMu.Lock()
	JOBS = append([]*webJobRec{job}, JOBS...)
	if len(JOBS) > 50 {
		JOBS = JOBS[:50]
	}
	jobsMu.Unlock()

	go func() {
		err := catch(fn)
		jobsMu.Lock()
		if err != nil { // surfaces as a red job row in the UI
			job.Status, job.Error = "error", err.Error()
		} else {
			job.Status = "ok"
		}
		job.Ended = webNow()
		jobsMu.Unlock()
		if err != nil {
			logf("%s failed: %s", label, err)
		}
	}()
	return job
}

func runJob(label string, fn func()) { webJob(label, fn) }

func webNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// The pages mbp serves live in web/: the dashboard, and the wait, start, create, JWT login and
// error pages ({key} placeholders are filled by webFmt).
var (
	//go:embed web/dashboard.html
	HTML string
	//go:embed web/wait.html
	WAIT_HTML string
	//go:embed web/start.html
	START_HTML string
	//go:embed web/create.html
	CREATE_HTML string
	//go:embed web/jwt.html
	JWT_HTML string
	//go:embed web/err.html
	ERR_HTML string
)

var JWT_USERS = []string{"admin@example.com", "alice@example.com", "bob@example.com"}

// --- template + small helpers -------------------------------------------------------

// webFmt fills the templates above: {key} -> value.
func webFmt(tmpl string, vals map[string]string) string {
	pairs := make([]string, 0, len(vals)*2)
	for k, v := range vals {
		pairs = append(pairs, "{"+k+"}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

func webErrHTML(title, msg string) string {
	return webFmt(ERR_HTML, map[string]string{"title": title, "msg": msg, "ui": uiHost()})
}

func webStr(v any) string { s, _ := v.(string); return s }

func webHas(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// webExe is how mbp starts itself again: a detached `serve`, or the re-exec below.
// MBP_SELF is set by the `mbp` wrapper, so under `go run .` this stays the wrapper
// rather than the temp build-dir binary that go run deletes when the parent exits.
func webExe() string {
	if self := os.Getenv("MBP_SELF"); self != "" {
		return self
	}
	return must1(os.Executable())
}

// webQuote is urllib.parse.quote(s, safe=""): percent-encode everything but
// unreserved characters (url.QueryEscape would turn a space into '+').
func webQuote(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(unreserved, s[i]) >= 0 {
			b.WriteByte(s[i])
		} else {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
	}
	return b.String()
}

// --- the HTTP handler ---------------------------------------------------------------

type webHandler struct{}

func (webHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	label, ok := webInstanceHost(r)
	if !ok && r.Method == "GET" && r.URL.Path == "/login" {
		webLogin(w, r)
		return
	}
	if !ok && r.Method == "GET" && r.URL.Path == "/logout" {
		webLogout(w)
		return
	}
	if !authorized(r) {
		webUnauthorized(w, r)
		return
	}
	if proxy := authProxies[label]; ok && proxy != nil {
		// only opening the page starts it, not the requests of a tab left open
		if start := map[string]func(){"mailpit": mailpitEnsure, "mitm": mitmEnsure}[label]; start != nil && r.Header.Get("Sec-Fetch-Mode") == "navigate" {
			if err := catch(start); err != nil {
				logf("%s did not start: %s", label, err)
			}
		}
		proxy.ServeHTTP(w, r)
		return
	}
	if ok {
		webServeInstanceHost(w, r, label)
		return
	}
	switch r.Method {
	case "GET":
		webGET(w, r)
	case "POST":
		webPOST(w, r)
	default:
		webSendJSON(w, 404, map[string]string{"error": "not found"})
	}
}

func webSend(w http.ResponseWriter, code int, body, ctype string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	io.WriteString(w, body)
}

func webSendJSON(w http.ResponseWriter, code int, body any) {
	webSend(w, code, string(must1(json.Marshal(body))), "application/json")
}

// webInstanceHost returns the instance name when this request arrived via the
// *.metabase.localhost catch-all, else ok=false.
func webInstanceHost(r *http.Request) (string, bool) {
	host := strings.SplitN(r.Host, ":", 2)[0]
	if host == DOMAIN || host == "localhost" || host == "127.0.0.1" || !strings.HasSuffix(host, "."+DOMAIN) {
		return "", false
	}
	return host[:len(host)-len("."+DOMAIN)], true
}

// webServeJWTIdP is the fake JWT identity provider for `jwt-identity-provider-uri` in
// config.yml. Metabase sends ?metabase_url=...&return_to=...; we pick a user and bounce
// back to /auth/sso.
func webServeJWTIdP(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	mb := strings.TrimRight(qs.Get("metabase_url"), "/")
	returnTo := "/"
	if v, ok := qs["return_to"]; ok && len(v) > 0 {
		returnTo = v[0]
	}
	user := qs.Get("user")
	if u, err := url.Parse(mb); err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), "."+DOMAIN) {
		got := mb
		if got == "" {
			got = "(none)"
		}
		webSend(w, 400, webErrHTML("Missing or foreign metabase_url", "Got: "+html.EscapeString(got)), "text/html; charset=utf-8")
		return
	}
	if user != "" {
		u := loginURL(mb, user, "")
		if returnTo != "/" {
			if i := strings.LastIndex(u, "&return_to="); i >= 0 {
				u = u[:i]
			}
			u += "&return_to=" + webQuote(returnTo)
		}
		w.Header().Set("Location", u)
		w.WriteHeader(302)
		return
	}
	q := url.Values{"metabase_url": {mb}, "return_to": {returnTo}}.Encode()
	users := ""
	for _, u := range JWT_USERS {
		users += fmt.Sprintf(`<a class=u href="/?%s&user=%s">%s</a>`, q, u, u)
	}
	webSend(w, 200, webFmt(JWT_HTML, map[string]string{"mb": html.EscapeString(mb), "users": users}), "text/html; charset=utf-8")
}

func webHasRoute(rid string) bool {
	for _, rt := range caddyRoutes() {
		if webStr(rt["@id"]) == rid {
			return true
		}
	}
	return false
}

// webServeInstanceHost is the catch-all behaviour: offer to start a stopped instance
// (wait page while it boots) or to create a new one. Only the button's POST starts one: any
// other request can come from a tab left open on an instance that was stopped on purpose.
func webServeInstanceHost(w http.ResponseWriter, r *http.Request, label string) {
	ui := uiHost()
	if label == "jwt" {
		webServeJWTIdP(w, r)
		return
	}
	if !validName(label) {
		webSend(w, 404, webFmt(ERR_HTML, map[string]string{
			"title": fmt.Sprintf("No route for %s.%s", label, DOMAIN),
			"msg":   fmt.Sprintf("An instance name has lowercase letters, digits and single hyphens, at most %d, like 66 or my-test. Some names are reserved.", maxName),
			"ui":    ui}), "text/html; charset=utf-8")
		return
	}
	iexists := instanceExists(label)
	if r.Method == "POST" && r.RequestURI == "/__mbp/create" && !iexists {
		n, _ := strconv.Atoi(r.Header.Get("Content-Length"))
		body := make([]byte, n)
		io.ReadFull(r.Body, body)
		form := map[string]string{}
		for _, kv := range strings.Split(string(body), "&") {
			if i := strings.Index(kv, "="); i >= 0 {
				form[kv[:i]] = kv[i+1:]
			}
		}
		version, _ := url.PathUnescape(form["version"])
		if !jobRunning("create " + label) {
			// Pinned first: the instance (and its log) exists while the jar downloads, so the dashboard shows its progress.
			if err := catch(func() { requirePremiumToken(label, version); pinVersion(label, version) }); err != nil {
				webSend(w, 400, webErrHTML("metabase-"+label+" was not created", html.EscapeString(err.Error())), "text/html; charset=utf-8")
				return
			}
			runJob("create "+label, func() { startInstance(label, false) })
		}
		w.Header().Set("Location", "/")
		w.WriteHeader(303)
		return
	}
	if iexists || jobRunning("create "+label) {
		stopped := instancePID(label) == 0 && !jobRunning("start "+label) && !jobRunning("restart "+label) && !jobRunning("create "+label)
		if r.Method == "POST" && r.RequestURI == "/__mbp/start" {
			if stopped {
				runJob("start "+label, func() { startInstance(label, false) })
			}
			w.WriteHeader(204)
			return
		}
		page, status := WAIT_HTML, "starting"
		if iexists && healthOf(label) && !webHasRoute(instanceRoute(label)) {
			app := instancePort(label)
			addAppRoute(instanceRoute(label), label, app) // running, but routed under another name
		} else if stopped {
			page, status = START_HTML, "stopped"
		}
		if strings.HasPrefix(r.RequestURI, "/api/") {
			webSendJSON(w, 503, map[string]string{"status": status})
			return
		}
		version := instanceVersion(label)
		if version == "" {
			version = "…"
		}
		webSend(w, 200, webFmt(page, map[string]string{"iid": label, "version": version, "ui": ui}), "text/html; charset=utf-8")
		return
	}
	if strings.HasPrefix(r.RequestURI, "/api/") {
		webSendJSON(w, 404, map[string]string{"error": "no instance " + label})
		return
	}
	ready := map[string]bool{}
	for _, j := range jars() {
		ready[j.Version] = j.Ready
	}
	vs := remoteVersions("")
	for v, ok := range ready {
		if ok && !webHas(vs, v) {
			vs = append(vs, v)
		}
	}
	slices.SortFunc(vs, func(a, b string) int { return slices.Compare(versionKey(b), versionKey(a)) })
	// 66 and 66-2 offer the newest 66 first, any other name the newest release
	ee := slices.DeleteFunc(slices.Clone(vs), func(v string) bool { return editionOf(v) != "ee" })
	major, _, _ := strings.Cut(label, "-")
	selected := or(newestMatch(ee, major), newestMatch(ee, ""))
	opts := ""
	for _, v := range vs {
		attr, note := "", " (download)"
		if v == selected {
			attr = " selected"
		}
		if ready[v] {
			note = ""
		}
		opts += fmt.Sprintf(`<option value="%s"%s>%s%s</option>`, v, attr, v, note)
	}
	if opts == "" {
		webSend(w, 502, webErrHTML("No Metabase versions found", "Docker Hub does not answer, and no version is downloaded."), "text/html; charset=utf-8")
		return
	}
	webSend(w, 200, webFmt(CREATE_HTML, map[string]string{"iid": label, "options": opts, "ui": ui}), "text/html; charset=utf-8")
}

func webGET(w http.ResponseWriter, r *http.Request) {
	p := strings.SplitN(r.RequestURI, "?", 2)[0]
	switch {
	case p == "/":
		webSend(w, 200, HTML, "text/html; charset=utf-8")
		return
	case p == "/api/state":
		webSendJSON(w, 200, state())
		return
	case strings.HasPrefix(p, "/api/log/"):
		webStreamLog(w, r, p[len("/api/log/"):])
		return
	case strings.HasPrefix(p, "/api/config/") && instanceExists(p[len("/api/config/"):]):
		webSend(w, 200, readFile(instanceConfig(p[len("/api/config/"):])), "text/plain; charset=utf-8")
		return
	case strings.HasPrefix(p, "/api/env/") && instanceExists(p[len("/api/env/"):]):
		webSend(w, 200, instanceEnvText(p[len("/api/env/"):]), "text/plain; charset=utf-8")
		return
	case p == "/traces":
		webTraces(w, "")
		return
	case strings.HasPrefix(p, "/traces/") && validName(p[len("/traces/"):]):
		webTraces(w, p[len("/traces/"):])
		return
	case strings.HasPrefix(p, "/src/"): // Jaeger link patterns (jaegerEnsure): /src/<name>/<code.file.path>[?L=<line>]
		iid, path, _ := strings.Cut(p[len("/src/"):], "/")
		q := r.URL.Query()
		if validName(iid) && path != "" {
			line, _ := strconv.Atoi(q.Get("L"))
			unquoted, err := url.PathUnescape(path)
			if err != nil {
				unquoted = path
			}
			w.Header().Set("Location", githubSourceURL(iid, unquoted, line, q.Get("fn")))
			w.WriteHeader(302)
			return
		}
	}
	webSendJSON(w, 404, map[string]string{"error": "not found"})
}

var webDownloadRE = regexp.MustCompile(`^v[01](\.\d+){2,}(-[\w.]+)?$`)

func webPOST(w http.ResponseWriter, r *http.Request) {
	path, _, _ := strings.Cut(r.RequestURI, "?")
	if path == "/api/login" {
		webSendJSON(w, 200, map[string]string{"Code": newLoginCode()})
		return
	}
	if path == "/api/purge-traces" {
		if err := catch(jaegerPurge); err != nil {
			webSendJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		webSendJSON(w, 200, map[string]any{"ok": true})
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 3 || parts[0] != "api" {
		webSendJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	cmd, arg := parts[1], parts[2]
	if cmd == "download" && webDownloadRE.MatchString(arg) {
		if jarDownloading(arg) != "" {
			webSendJSON(w, 409, map[string]string{"error": arg + " is already downloading"})
			return
		}
		job := webJob("download "+arg, func() { downloadJar(arg) })
		webSendJSON(w, 202, map[string]any{"ok": true, "job": job.ID})
		return
	}
	if !instanceExists(arg) {
		webSendJSON(w, 404, map[string]string{"error": "no instance " + arg})
		return
	}
	if cmd == "config" {
		writeFile(instanceConfig(arg), string(must1(io.ReadAll(r.Body))))
		webSendJSON(w, 200, map[string]any{"ok": true})
		return
	}
	actions := map[string]func() *webJobRec{
		"start": func() *webJobRec { return webJob("start "+arg, func() { startInstance(arg, true) }) },
		"stop":  func() *webJobRec { return webJob("stop "+arg, func() { stopInstance(arg) }) },
		"restart": func() *webJobRec {
			return webJob("restart "+arg, func() { stopInstance(arg); startInstance(arg, false) })
		},
		"reset": func() *webJobRec { return webJob("reset "+arg, func() { resetInstance(arg, true) }) },
		"rm":    func() *webJobRec { return webJob("rm "+arg, func() { removeInstance(arg) }) },
		"sdk": func() *webJobRec {
			return webJob("sdk "+arg, func() {
				if sdkRunning(arg) {
					sdkStop(arg)
				} else {
					sdkStart(arg, "", false)
				}
			})
		},
		"profile": func() *webJobRec {
			return webJob("profile "+arg, func() {
				setProfiling(arg, !profiling(arg))
				stopInstance(arg)
				startInstance(arg, false)
			})
		},
		"mitm": func() *webJobRec { return webJob("mitm "+arg, func() { setMitm(arg, !mitmOn(arg)) }) },
	}
	act, ok := actions[cmd]
	if !ok {
		webSendJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if jobRunning(cmd + " " + arg) {
		webSendJSON(w, 409, map[string]string{"error": cmd + " " + arg + " is already running"})
		return
	}
	webSendJSON(w, 202, map[string]any{"ok": true, "job": act().ID})
}

// webStreamLog is stream_log: `tail -F` piped out as server-sent events.
func webStreamLog(w http.ResponseWriter, r *http.Request, name string) {
	path := logPath(name)
	if path == "" {
		webSendJSON(w, 404, map[string]string{"error": "no log for " + name})
		return
	}
	// the file may not exist yet (a fresh instance still downloading its jar): stream
	// anyway and let tailFollow wait for it, because a 404 kills the EventSource for good
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	var from int64
	if path == MBP_LOG {
		from = mbpLogStart
	}
	tailFollow(r.Context(), path, from, func(line string) bool {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", strings.TrimRight(line, " \t\r\n")); err != nil {
			return false // BrokenPipeError / ConnectionResetError
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	})
}

// mbpLogStart is the size of mbp.log when this `serve` started: the dashboard shows the log from there on.
// The file keeps the older lines (a crash of the previous one, for example).
var mbpLogStart int64

// tailFollow is `tail -F path` from the byte offset `from`: it hands `send` the backlog line by line, then
// every line appended after it, and stops when send returns false or ctx is done.
// A polling goroutine is less code than piping a subprocess, and Windows has no tail.
// ponytail: no rotation handling (tail -F reopens a replaced file); mbp only appends.
func tailFollow(ctx context.Context, path string, from int64, send func(string) bool) {
	const backlog = 2 << 20 // cap the first read: a long-running instance log reaches MBs
	f, err := os.Open(path)
	for err != nil { // not there yet: wait for it rather than giving up
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		f, err = os.Open(path)
	}
	defer f.Close()
	trimmed := false
	if st, err := f.Stat(); err == nil {
		if from > st.Size() { // the file was emptied or deleted since
			from = 0
		}
		if st.Size()-from > backlog {
			from = st.Size() - backlog
			trimmed = true
		}
		f.Seek(from, io.SeekStart)
	}
	buf, _ := io.ReadAll(f) // leaves f at EOF, where the follow loop picks up
	if i := bytes.IndexByte(buf, '\n'); trimmed && i >= 0 {
		buf = buf[i+1:] // the seek landed mid-line
	}
	for _, line := range strings.Split(strings.TrimRight(string(buf), "\n"), "\n") {
		if !send(line) {
			return
		}
	}
	rd := bufio.NewReader(f)
	partial := ""
	for {
		line, err := rd.ReadString('\n')
		if err == nil {
			if !send(partial + line) {
				return
			}
			partial = ""
			continue
		}
		partial += line // a half-written line: keep it until its newline arrives
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// SRC_MTIME is the mtime of the newest .go or web/ file at startup. Under `go run .` an edit is enough to trigger the
// re-exec below; for a compiled binary with no sources at hand it is the binary itself,
// so a rebuild triggers it instead.
var SRC_MTIME = webSrcMtime()

func webSrcMtime() time.Time {
	newest := time.Time{}
	for _, f := range append(must1(filepath.Glob(filepath.Join(SCRIPT_DIR, "*.go"))), must1(filepath.Glob(filepath.Join(SCRIPT_DIR, "web/*")))...) {
		if t := mtime(f); t.After(newest) {
			newest = t
		}
	}
	if newest.IsZero() {
		newest = mtime(must1(os.Executable()))
	}
	return newest
}

var uiServer = webServer()

// restartIfSourceChanged re-execs `serve` after the binary is rebuilt.
//
// `mbp serve` is long-lived, and the dashboard and the catch-all page start instances
// inside it: stale code there launches them the old way however new the script on disk
// is. That bit once as an instance that would not boot -- an old launch line -- which no new guard can catch from inside the stale process. So re-exec on
// edit, once no job is in flight (a build or download would die with us).
func restartIfSourceChanged() {
	exe := webExe()
	jobsMu.Lock()
	busy := false
	for _, j := range JOBS {
		if j.Status == "running" {
			busy = true
			break
		}
	}
	jobsMu.Unlock()
	changed := webSrcMtime()
	if changed.Equal(SRC_MTIME) || busy {
		return
	}
	if os.Getenv("MBP_SELF") != "" { // `go run`: source that does not compile would end the web UI, and SSO with it
		if err := catch(func() { runIn(SCRIPT_DIR, "go", "build", "-o", os.DevNull, ".") }); err != nil {
			SRC_MTIME = changed // try again after the next edit, not every 5 s
			warnf("mbp source changed but does not compile, the web UI keeps the old code: %s", err)
			return
		}
		if !webSrcMtime().Equal(changed) {
			return // edited during the build: check that version first
		}
	}
	logf("mbp source changed, restarting the web UI")
	uiServer.Close() // on Windows this process outlives execReplace, and would keep the port from the new one
	execReplace([]string{exe, "serve"}, os.Environ())
}

// keepCatchallLast re-appends the catch-all: anything else that appends Caddy routes
// would land after ours, so re-append it to keep it last.
func keepCatchallLast() {
	for {
		time.Sleep(5 * time.Second)
		if err := catch(func() {
			restartIfSourceChanged()
			if caddyRunning() {
				ensureCatchall()
			}
		}); err != nil {
			logf("catch-all check failed: %s", err)
		}
	}
}

func serve() {
	if st, err := os.Stat(MBP_LOG); err == nil {
		mbpLogStart = st.Size()
	}
	logf("mbp web UI on http://localhost:%d (home=%s)", UI_PORT, HOME)
	go keepCatchallLast()
	go watchHealth()
	if err := uiServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		must(err)
	}
	select {} // closed by restartIfSourceChanged: its execReplace ends this process
}

// webServer refuses a browser's cross-origin POST before webHandler sees it: the login cookie is SameSite=Strict,
// but every instance is the same site as the dashboard.
func webServer() *http.Server {
	return &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", UI_PORT), Handler: http.NewCrossOriginProtection().Handler(webHandler{})}
}
