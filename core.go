// mbp — the Metabase playground. Entry point: the `mbp` shell launcher runs `go run .` here.
//
// Runs versioned Metabase EE/OSS jars as native `java -jar` processes backed by a
// script-managed Postgres, with mailpit and a bare git repo per instance for
// remote-sync, routed through Caddy at *.metabase.localhost. Java, Caddy, Mailpit
// and Postgres are found on PATH or downloaded into $HOME/bin on demand, where $HOME
// is the state dir (METABASE_PLAYGROUND_HOME, default ~/.metabase-playground).
// The web UI lives at https://metabase.localhost and calls this package directly
// (no shelling out), so failures surface as job errors.
//
//	mbp help
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// --- error handling ----------------------------------------------------------
//
// An Err can be raised from anywhere and is caught in main() and in the UI's job
// runner, as an exception would be: fail() panics, and recoverErr() at the two boundaries (main, run_job) turns it
// back into a message. Everything else stays free of error plumbing.
// ponytail: panic/recover instead of threading `error` through ~200 functions.

// Err is a user-facing failure: a bad argument, a missing tool, a dead service.
type Err struct{ Msg string }

func (e Err) Error() string { return e.Msg }

// fail panics with an Err. Recovered by recoverErr at the CLI/job boundary.
func fail(format string, a ...any) {
	panic(Err{fmt.Sprintf(format, a...)})
}

// must panics with err when it is not nil (an internal failure, still an Err).
func must(err error) {
	if err != nil {
		panic(Err{err.Error()})
	}
}

// must1 is must for a one-value-plus-error call: v := must1(os.ReadFile(p)).
func must1[T any](v T, err error) T {
	must(err)
	return v
}

// recoverErr turns a recovered panic into an error; re-panics anything that is
// not an Err or a plain error, so real bugs still show their stack.
func recoverErr(dst *error) {
	r := recover()
	if r == nil {
		return
	}
	switch e := r.(type) {
	case Err:
		*dst = e
	case error:
		*dst = e
	default:
		panic(r)
	}
}

// catch runs fn and returns the Err it failed with, if any.
func catch(fn func()) (err error) {
	defer recoverErr(&err)
	fn()
	return
}

// --- globals -----------------------------------------------------------------

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func home() string {
	h, err := os.UserHomeDir()
	must(err)
	return h
}

// scriptDir is the repo directory: where config.yml, log4j2-mbp.xml and the
// ../embedding-sdk-playground sibling live. It is the directory of this source file,
// which the compiler records, because that is right under both `go run .` (where the
// executable sits in a temp build dir) and a binary built from this checkout. A binary
// moved away from its sources falls back to its own directory.
func scriptDir() string {
	if _, self, _, ok := runtime.Caller(0); ok && exists(filepath.Join(filepath.Dir(self), "config.yml")) {
		return filepath.Dir(self)
	}
	exe, err := os.Executable()
	must(err)
	p, err := filepath.EvalSymlinks(exe)
	if err != nil {
		p = exe
	}
	return filepath.Dir(p)
}

var (
	SCRIPT_DIR = scriptDir()
	HOME       = filepath.Clean(env("METABASE_PLAYGROUND_HOME", filepath.Join(home(), ".metabase-playground")))
	// Caddy's admin API, in the format of the variable Caddy itself reads. It has no login, so it is a socket in our
	// home (0200), not a port. Windows keeps the port: Caddy's Origin check on it stops web pages.
	CADDY_ADMIN = env("CADDY_ADMIN", map[bool]string{true: "localhost:2019", false: "unix/" + HOME + "/caddy.sock"}[runtime.GOOS == "windows"])
	PG_PORT     = envInt("MB_DB_PORT", 5432)
	PG_DATA     = filepath.Join(HOME, "pg/data")
	PG_SOCK     = filepath.Join(HOME, "pg")
	PG_LOG      = filepath.Join(HOME, "pg/postgres.log")
	PG_USER     = "metabase"
	MAIL_SMTP   = envInt("MAIL_SMTP_PORT", 1025)
	MAIL_WEB    = envInt("MAIL_WEB_PORT", 8125) // not 1080 (Tailscale)
	// the jar's log4j2.xml plus log4j2-mbp.xml merged (composite config): drops the /livez, /readyz request-log lines
	JAVA_OPTS = append(strings.Fields(env("JAVA_OPTS", "-Xmx2g")),
		"-Dlog4j2.configurationFile=log4j2.xml,"+filepath.Join(SCRIPT_DIR, "log4j2-mbp.xml"))
	UI_PORT         = envInt("MBP_UI_PORT", 4098)
	DOMAIN          = "metabase.localhost"
	HTTPS_PORT_FILE = filepath.Join(HOME, "https-port") // written by caddyListen, removed by `mbp down`
	UI_ROUTE        = "mbp-ui"
	CATCHALL        = "mbp-catchall"
	MBP_LOG         = filepath.Join(HOME, "mbp.log")
	MBP_PIDFILE     = filepath.Join(HOME, "mbp.pid")

	// registry tags/list gives the whole history in one call; Docker Hub's own tag API stops after 1000 tags.
	DOCKER_REPOS = map[string]string{"ee": "metabase/metabase-enterprise", "oss": "metabase/metabase"}

	TAG_RE    = regexp.MustCompile(`^v[01](\.\d+)+(-beta|-rc\d*)?$`) // skips `latest`, `v1.66.x`, `v1.64-lts`
	ID_RE     = regexp.MustCompile(`^[0-9]+(-[0-9]+)?$`)             // release instances: a major, or major-suffix
	DEV_ID_RE = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$`)      // dev instances: a branch slug, also a hostname label
	COMMANDS  = set("help", "-h", "--help", "selftest", "serve", "ui", "ls", "versions", "available", "download",
		"down", "stop", "pg", "tools", "sdk", "login", "token", "dev", "jwt", "mailpit",
		"jaeger", "mitm", "sdk-api")

	JAEGER_UI = envInt("MBP_JAEGER_PORT", 16686) // Jaeger UI + query API (one shared Jaeger for every instance)
	OTLP_HTTP = envInt("MBP_OTLP_PORT", 4318)    // OTLP/HTTP receiver Metabase's SDK and the Java agent export to: an otelcol-contrib
	// that renames the agent's server spans ("GET" -> "GET /api/card/1"; Jetty reports no route) and forwards to Jaeger on OTLP_HTTP + 1
	JAEGER_DIR = filepath.Join(HOME, "jaeger") // config.yaml, badger/ (trace store), jaeger.log, jaeger.pid

	OS   = map[string]string{"darwin": "mac", "linux": "linux", "windows": "windows"}[runtime.GOOS]
	ARCH = map[string]string{"arm64": "arm64", "amd64": "amd64"}[runtime.GOARCH]
	EXE  = map[bool]string{true: ".exe", false: ""}[runtime.GOOS == "windows"]
	BIN  = filepath.Join(HOME, "bin")

	// Pinned runtimes, downloaded into bin/<tool>/<version>/ when not on PATH
	// (java/caddy/mailpit/jaeger/node) or always (pg/otel/mitm, see tool()).
	TOOL_VERSIONS = map[string]string{"java": "21", "caddy": "2.11.9", "mailpit": "1.34.1",
		"pg": "17.12.0", "jaeger": "2.23.0", "otel": "2.34.0", "otelcol": "0.166.0",
		"mitm": "12.3.0",  // 12.3.2 has no build for Intel Macs
		"node": "24.24.0"} // not 26: the SDK playground's jsonwebtoken needs SlowBuffer, which Node 25 removed
)

func init() {
	// `go run .` must run inside the module, so the `mbp` wrapper chdirs there and
	// passes the directory the user actually stood in; relative paths (an export, an
	// import, `dev <path>`) have to resolve against that, not against the repo.
	if cwd := os.Getenv("MBP_CWD"); cwd != "" {
		must(os.Chdir(cwd))
	}
	if OS == "" {
		OS = runtime.GOOS
	}
	if ARCH == "" {
		ARCH = runtime.GOARCH
	}
}

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// --- helpers -----------------------------------------------------------------

func logf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	line := time.Now().Format("2006-01-02 15:04:05") + " " + msg + "\n"
	if stderrIsLog() { // `serve` has stderr -> mbp.log already
		fmt.Fprint(os.Stderr, line)
		return
	}
	fmt.Fprintf(os.Stderr, "\033[36m==>\033[0m %s\n", msg)
	if f, err := os.OpenFile(MBP_LOG, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(line)
		f.Close()
	}
}

func stderrIsLog() bool {
	a, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	b, err := os.Stat(MBP_LOG)
	return err == nil && os.SameFile(a, b)
}

func warnf(format string, a ...any) { logf("warn: "+format, a...) }

// httpReq is the one HTTP call everything goes through (urllib.request.urlopen).
// A non-2xx response is an Err, like urllib's HTTPError.
func httpReq(method, url string, body []byte, headers map[string]string, timeout time.Duration) []byte {
	return httpReqVia(nil, method, url, body, headers, timeout)
}

// httpReqVia is httpReq over a transport of its own; nil is the default one.
func httpReqVia(via http.RoundTripper, method, url string, body []byte, headers map[string]string, timeout time.Duration) []byte {
	if method == "" {
		method = map[bool]string{true: "POST", false: "GET"}[body != nil]
	}
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := must1(http.NewRequest(method, url, rdr))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: timeout, Transport: via}).Do(req)
	must(err)
	defer resp.Body.Close()
	out := must1(io.ReadAll(resp.Body))
	if resp.StatusCode >= 300 {
		fail("HTTP %d %s: %s", resp.StatusCode, url, strings.TrimSpace(string(out)))
	}
	return out
}

func httpGet(url string) []byte { return httpReq("GET", url, nil, nil, 0) }

// httpJSON GETs url and unmarshals into v (a pointer).
func httpJSON(url string, v any) {
	must(json.Unmarshal(httpGet(url), v))
}

// caddyAPI talks to the Caddy admin API; body is marshalled when non-nil.
func caddyAPI(method, path string, body any) []byte {
	var data []byte
	if body != nil {
		data = must1(json.Marshal(body))
	}
	base, via := "http://"+CADDY_ADMIN, http.RoundTripper(nil)
	if sock, ok := strings.CutPrefix(CADDY_ADMIN, "unix/"); ok {
		base, via = "http://127.0.0.1", &http.Transport{DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			}}
	}
	return httpReqVia(via, method, base+path, data, map[string]string{"Content-Type": "application/json"}, 0)
}

// lock serializes what name stands for between every mbp process (two `mbp start`, `mbp serve`) and goroutine:
// `defer lock("caddy")()`. Not reentrant.
func lock(name string) (unlock func()) {
	mkdirAll(filepath.Join(HOME, "locks"))
	return lockFile(filepath.Join(HOME, "locks", name))
}

func portInUse(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// readPid returns the live pid in path, or 0. postmaster.pid has more lines after the pid.
func readPid(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
	if err != nil || !pidAlive(pid) {
		return 0
	}
	return pid
}

// killPidfile SIGTERMs and waits for exit (SIGKILL after timeout), so a restart never
// sees the old process still answering health checks or holding a directory lock (Badger).
func killPidfile(path string, timeout time.Duration) {
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if pid := readPid(path); pid != 0 {
		signalTerm(pid)
		deadline := time.Now().Add(timeout)
		for pidAlive(pid) {
			if time.Now().After(deadline) {
				signalKill(pid)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	os.Remove(path)
}

// spawn starts a detached background process, stdout+stderr -> logfile, pid -> pidfile.
func spawn(argv []string, logfile, pidfile string, extraEnv map[string]string, cwd string) int {
	out := must1(os.OpenFile(logfile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644))
	defer out.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = out, out, nil
	cmd.Dir = cwd
	cmd.Env = envWith(extraEnv)
	cmd.SysProcAttr = detachAttr() // detached, and a process group of its own
	must(cmd.Start())
	pid := cmd.Process.Pid
	must(os.WriteFile(pidfile, []byte(strconv.Itoa(pid)), 0o644))
	go cmd.Wait() // reap it: a zombie still counts as alive, and killPidfile would wait for all of its timeout
	return pid
}

// envWith is os.environ plus extra, in exec.Cmd form.
func envWith(extra map[string]string) []string {
	out := os.Environ()
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// openURL asks the desktop to open url, and stays quiet when there is no opener (a
// headless box, or a Windows without rundll32 on PATH).
func openURL(url string) {
	argv := []string{"xdg-open", url}
	switch runtime.GOOS {
	case "darwin":
		argv = []string{"open", url}
	case "windows":
		argv = []string{"rundll32", "url.dll,FileProtocolHandler", url}
	}
	if p, err := exec.LookPath(argv[0]); err == nil {
		exec.Command(p, argv[1:]...).Start()
	}
}

// run executes argv and returns its stdout, failing with the combined output on a non-zero exit.
func run(argv ...string) string {
	cmd := exec.Command(argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		fail("%s failed: %s%s", argv[0], stderr.String(), stdout.String())
	}
	return stdout.String()
}

// runIn is run with a working directory.
func runIn(dir string, argv ...string) string {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		fail("%s failed: %s%s", argv[0], stderr.String(), stdout.String())
	}
	return stdout.String()
}

// runOK executes argv, discarding output, and reports whether it exited 0.
func runOK(argv ...string) bool {
	return exec.Command(argv[0], argv[1:]...).Run() == nil
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func mtime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func mkdirAll(path string) { must(os.MkdirAll(path, 0o755)) }

func writeFile(path, text string) {
	mkdirAll(filepath.Dir(path))
	must(os.WriteFile(path, []byte(text), 0o644))
}

func readFile(path string) string { return string(must1(os.ReadFile(path))) }

// posixCksum is the POSIX `cksum` CRC (ports hash through it; changing the seed in
// instancePort moves every port).
func posixCksum(data []byte) uint32 {
	var crc uint32
	upd := func(b byte) {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	for _, b := range data {
		upd(b)
	}
	for n := len(data); n != 0; n >>= 8 {
		upd(byte(n & 0xFF))
	}
	return ^crc
}
