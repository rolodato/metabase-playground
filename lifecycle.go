package main

// Instance lifecycle: the config file, the env and JVM flags a JVM is started with,
// health polling, and start/stop/reset/remove. Plus the JWT SSO login link.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// --- JWT SSO login -------------------------------------------------------------

func b64url(b []byte) string {
	return base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString(b)
}

// JWT_GROUPS is the "groups" claim per user: with jwt-group-sync (config.yml) a JWT login
// makes the user's groups exactly these, matched by name. A user not listed gets no claim,
// so Metabase leaves their groups alone.
var JWT_GROUPS = map[string][]string{"alice@example.com": {"Data Analysts"}}

// loginURL mints a short-lived HS256 JWT for the fake identity provider's /auth/sso.
// email "" means admin@example.com; key "" means jwtSecret().
func loginURL(siteURL, email, key string) string {
	if email == "" {
		email = "admin@example.com"
	}
	if key == "" {
		key = jwtSecret()
	}
	now := time.Now().Unix()
	h := b64url([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := map[string]any{"email": email, "iat": now, "exp": now + 180}
	if groups := JWT_GROUPS[email]; groups != nil {
		claims["groups"] = groups
	}
	p := b64url(must1(json.Marshal(claims)))
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(h + "." + p))
	sig := b64url(mac.Sum(nil))
	return fmt.Sprintf("%s/auth/sso?jwt=%s.%s.%s&return_to=/", siteURL, h, p, sig)
}

func login(siteURL, email string) {
	url := loginURL(siteURL, email, "")
	fmt.Println(url)
	openURL(url)
}

// --- config file ---------------------------------------------------------------

// instanceConfig is the per-instance Metabase config file; seeded from config.yml
// (comments stripped) on first use.
func instanceConfig(iid string) string {
	path := filepath.Join(instanceDir(iid), "config.yml")
	if !exists(path) {
		mkdirAll(instanceDir(iid))
		var out []string
		for _, l := range strings.SplitAfter(readFile(filepath.Join(SCRIPT_DIR, "config.yml")), "\n") {
			if !strings.HasPrefix(strings.TrimLeft(l, " \t"), "#") {
				out = append(out, l)
			}
		}
		writeFile(path, strings.Join(out, ""))
	}
	return path
}

// dropStaleAPIKeys deletes the API keys the config file must replace: Metabase skips a key whose name exists, so
// without this one from before secrets/api-key was regenerated would work for ever.
func dropStaleAPIKeys(iid string) {
	db := instanceDBName(iid)
	if !pgOne(pgQuery("SELECT 1 FROM pg_tables WHERE schemaname = 'public' AND tablename = 'api_key'", db)) {
		return // a new instance, or a Metabase version without API keys
	}
	if strings.Contains(readFile(instanceConfig(iid)), "{{ env MBP_API_KEY }}") { // key_prefix is the first 7 characters
		pgQuery(fmt.Sprintf("DELETE FROM api_key WHERE name = 'Admin API Key' AND key_prefix <> '%s'", secret("api-key")[:7]), db)
	}
}

// sessionSecret is the per-instance MB_SESSION_SECRET_KEY, generated once
// (changing it logs out every session).
func sessionSecret(iid string) string {
	path := filepath.Join(instanceDir(iid), "session-secret")
	if !exists(path) {
		mkdirAll(instanceDir(iid))
		b := make([]byte, 32)
		must1(rand.Read(b))
		writeFile(path, hex.EncodeToString(b))
	}
	return strings.TrimSpace(readFile(path))
}

// instanceJavaOpts is every JVM flag an instance is started with. One builder, so
// `mbp <id> env` and the dashboard's env button show the command startInstance actually
// runs; they drifted when the socket REPL flag was added to only one of them.
func instanceJavaOpts(iid string) []string {
	out := append([]string{}, JAVA_OPTS...)
	out = append(out, otelArgs(iid)...)
	if mitmOn(iid) {
		out = append(out, mitmJavaOpts(iid)...)
	}
	out = append(out, replJavaOpts(iid)...)
	return out
}

func instanceEnv(iid string) map[string]string {
	app := instancePort(iid)
	env := map[string]string{
		"MB_DB_TYPE": "postgres", "MB_DB_DBNAME": instanceDBName(iid), "MB_DB_HOST": "localhost",
		"MB_DB_PORT": fmt.Sprint(PG_PORT), "MB_DB_USER": PG_USER, "MB_DB_PASS": pgPass(),
		"MB_JETTY_HOST": "127.0.0.1", "MB_JETTY_PORT": fmt.Sprint(app), "MB_SITE_URL": instanceURL(iid),
		"MB_CONFIG_FILE_PATH":  instanceConfig(iid),
		"MB_JWT_SHARED_SECRET": jwtSecret(), "MB_ENCRYPTION_SECRET_KEY": encryptionKey(),
		"MB_DISABLE_LEGACY_STARTUP_ENCRYPTION": "true", // refuse to start rather than encrypt unencrypted rows
		"MB_SESSION_SECRET_KEY":                sessionSecret(iid),
		"MB_PLUGINS_DIR":                       filepath.Join(instanceDir(iid), "plugins"),
		"MBP_ID":                               iid,                // for {{ env MBP_ID }} in config.yml (email-from-address, embedding-app-origins-sdk)
		"MBP_HOST":                             uiHost(),           // for {{ env MBP_HOST }} in config.yml: metabase.localhost, with the port when it is not 443
		"MBP_API_KEY":                          secret("api-key"),  // for {{ env MBP_API_KEY }} in config.yml
		"MBP_PASSWORD":                         secret("password"), // for {{ env MBP_PASSWORD }} in config.yml: every test user's
		"MBP_GIT_URL":                          gitURL(iid),        // for {{ env MBP_GIT_URL }} in config.yml (remote-sync-url); creates git/<id>.git
		"MB_COLORIZE_LOGS":                     "false",            // log is a file; ANSI codes just render as [35m
	}
	if tok := premiumToken(iid); tok != "" { // not set when empty: that would hide one saved in Admin
		env["MB_PREMIUM_EMBEDDING_TOKEN"] = tok
	}
	if mitmOn(iid) { // webhooks and GeoJSON files refuse a loopback address, and through the proxy every address is one
		webhooks := "MB_HTTP_CHANNEL_ALLOWED_NETWORKS"
		if instanceMajor(iid) < 64 { // renamed in 64, which warns about the old name
			webhooks = "MB_HTTP_CHANNEL_HOST_STRATEGY"
		}
		env[webhooks], env["MB_GEOJSON_ALLOWED_NETWORKS"] = "allow-all", "allow-all"
	}
	if profiling(iid) { // Metabase's own OpenTelemetry instrumentation (metabase.tracing): api.request roots with the URL,
		// task.* roots per Quartz job, QP stages, sync, search, named app-DB ops. The agent (otelArgs) adds the SQL.
		env["MB_TRACING_ENABLED"] = "true"
		env["MB_TRACING_ENDPOINT"] = fmt.Sprintf("http://127.0.0.1:%d/v1/traces", OTLP_HTTP)
		env["MB_TRACING_SERVICE_NAME"] = "metabase-" + iid
		// every group but `quartz`: its scheduler-internal spans (quartz.db.execute/commit on each tick) are
		// hundreds of one-span traces per minute; the jobs themselves are the `tasks` group
		env["MB_TRACING_GROUPS"] = "api,qp,sync,tasks,search,db-user,db-app,events,transforms"
	}
	return env
}

// instanceEnvText is what startInstance would launch: env vars (KEY=value, sorted) then
// the java command line.
func instanceEnvText(iid string) string {
	env := instanceEnv(iid)
	for _, k := range []string{"MB_ENCRYPTION_SECRET_KEY", "MB_DB_PASS", "MB_SESSION_SECRET_KEY",
		"MB_JWT_SHARED_SECRET", "MBP_API_KEY", "MBP_PASSWORD", "MB_PREMIUM_EMBEDDING_TOKEN"} {
		v, ok := env[k] // censor secrets: first and last 4 chars (shorter values are fully masked)
		switch {
		case !ok:
		case len(v) > 8:
			env[k] = v[:4] + "…" + v[len(v)-4:]
		case v != "":
			env[k] = "…"
		default:
			env[k] = ""
		}
	}
	java, _ := toolLocal("java", "java") // not tool(): it would wait for the download of a launch in progress
	if java == "" {
		java = "java"
	}
	cmd := append([]string{java}, instanceJavaOpts(iid)...)
	cmd = append(cmd, "-jar", instanceJar(iid)) // not resolveJar: while the instance launches, that waits for its download or build
	return envLines(env) + "\n# command\n" + strings.Join(cmd, " ") + "\n"
}

// envLines is env as sorted KEY=value lines, unquoted, so `env (mbp env <id>) <cmd>` works in fish
// (one arg per line) and `env $(mbp env <id>) <cmd>` in sh while no value has a space.
func envLines(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, env[k])
	}
	return b.String()
}

// --- health --------------------------------------------------------------------

func healthy(port int) bool {
	var out struct {
		Status string `json:"status"`
	}
	err := catch(func() {
		body := httpReq("GET", fmt.Sprintf("http://localhost:%d/livez", port), nil, nil, time.Second)
		must(json.Unmarshal(body, &out))
	})
	return err == nil && out.Status == "ok"
}

// HEALTH is iid -> bool, refreshed by watchHealth() in serve(); the UI never probes
// instances itself. watchHealth writes it from a goroutine while the HTTP handlers read it.
var (
	healthMu sync.RWMutex
	HEALTH   = map[string]bool{}
)

func healthOf(iid string) bool {
	healthMu.RLock()
	defer healthMu.RUnlock()
	return HEALTH[iid]
}

func setHealth(m map[string]bool) {
	healthMu.Lock()
	HEALTH = m
	healthMu.Unlock()
}

func watchHealth() {
	for {
		m := map[string]bool{}
		ents, _ := os.ReadDir(filepath.Join(HOME, "instances"))
		for _, e := range ents {
			if iid := e.Name(); validID(iid) {
				m[iid] = instancePID(iid) != 0 && healthy(lcAppPort(iid))
			}
		}
		setHealth(m)
		time.Sleep(5 * time.Second)
	}
}

func lcAppPort(iid string) int { return instancePort(iid) }

func waitHealth(iid string, port int) {
	for !healthy(port) {
		if instancePID(iid) == 0 {
			fail("metabase-%s exited during startup; see %s", iid, filepath.Join(instanceDir(iid), "metabase.log"))
		}
		time.Sleep(2 * time.Second)
	}
}

// waitReady waits for /readyz: /livez is ok as soon as Jetty is up, before the config
// file's settings (jwt-enabled) are applied, so the SSO link would answer "SSO has not
// been enabled". /readyz is ok only once initialization is complete.
func waitReady(iid string, port int, timeout time.Duration) {
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) && instancePID(iid) != 0 {
		var out struct {
			Status string `json:"status"`
		}
		err := catch(func() {
			body := httpReq("GET", fmt.Sprintf("http://localhost:%d/readyz", port), nil, nil, 2*time.Second)
			must(json.Unmarshal(body, &out))
		})
		if err == nil && out.Status == "ok" {
			return
		}
		time.Sleep(time.Second)
	}
	if instancePID(iid) == 0 { // /livez was ok, then a later startup step (the config file, say) failed
		fail("metabase-%s exited during startup; see %s", iid, filepath.Join(instanceDir(iid), "metabase.log"))
	}
}

// --- start / stop --------------------------------------------------------------

func startInstance(iid string, doOpen bool) {
	checkID(iid)
	if instancePID(iid) == 0 { // before the download or build of the jar
		requirePremiumToken(iid)
	}
	jar := resolveJar(iid)
	app := instancePort(iid)
	d := instanceDir(iid)
	mkdirAll(filepath.Join(d, "plugins"))
	// before the JVM and Jaeger: it picks the HTTPS port their URLs need
	ensureCaddy()
	if instancePID(iid) != 0 {
		logf("metabase-%s already running (backend:%d)", iid, app)
	} else {
		pgEnsure()
		ensureDB(instanceDBName(iid))
		dropStaleAPIKeys(iid)
		mailpitEnsure()
		gw := otelArgs(iid)
		if len(gw) > 0 {
			jaegerEnsure()
		}
		rp := replJavaOpts(iid)
		extra := ""
		if len(gw) > 0 {
			extra += ", tracing->jaeger"
		}
		if mitmOn(iid) {
			mitmEnsure()
			mitmWait(mitmPort(iid))
			extra += ", mitm"
		}

		if len(rp) > 0 {
			extra += fmt.Sprintf(", repl:%d", replPort(iid))
		}
		logf("Starting metabase-%s from %s (backend:%d%s, git:%s)", iid, filepath.Base(jar), app, extra, gitRepo(iid))
		argv := append([]string{tool("java", "")}, instanceJavaOpts(iid)...)
		argv = append(argv, "-jar", jar)
		// in its own dir: Metabase makes the plugins path relative to the cwd, which fails across Windows drives
		spawn(argv, filepath.Join(d, "metabase.log"), filepath.Join(d, "metabase.pid"), instanceEnv(iid), d)
	}
	addAppRoute(instanceRoute(iid), iid, app)
	if web, _ := sdkPorts(iid); portInUse(web) {
		addSDKRoutes(iid)
	}
	logf("Waiting for metabase-%s to be healthy...", iid)
	waitHealth(iid, app)
	waitReady(iid, app, 0) // started means SSO works: `mbp login <id>` right after must not hit "SSO has not been enabled"
	logf("metabase-%s is ready at %s", iid, instanceURL(iid))
	if doOpen { // the dashboard's start and reset; no login: Metabase shows home or its login page (`mbp login <id>` logs in)
		openURL(instanceURL(iid))
	}
}

// stopping reports that stopInstance, of any mbp process, waits for the JVM `pid` to exit. A mark left by a killed mbp
// names a pid that is gone.
func stopping(iid string, pid int) bool {
	return pid != 0 && readPid(filepath.Join(instanceDir(iid), "stopping")) == pid
}

func stopInstance(iid string) {
	checkID(iid)
	if pid := readPid(buildPidfile(iid)); pid != 0 {
		logf("Stopping the build of %s", iid)
		killTree(pid)
		killPidfile(buildPidfile(iid), 0)
	}
	pidf := filepath.Join(instanceDir(iid), "metabase.pid")
	if exists(pidf) {
		logf("Stopping metabase-%s", iid)
		mark := filepath.Join(instanceDir(iid), "stopping")
		writeFile(mark, readFile(pidf))
		killPidfile(pidf, 0)
		os.Remove(mark)
	} else {
		logf("metabase-%s not running", iid)
	}
	removeRoute(instanceRoute(iid))
	sdkStop(iid)
	removeRoute("svc-sdk-" + iid)
	removeRoute("svc-sdk-api-" + iid)
}

func resetInstance(iid string, doOpen bool) {
	wasRunning := instancePID(iid) != 0
	stopInstance(iid)
	pgEnsure()
	resetDB(instanceDBName(iid))
	if wasRunning {
		startInstance(iid, doOpen)
	} else {
		logf("DB reset. Start with: mbp %s", iid)
	}
}

// removeInstance stops, drops the app DB, and deletes instances/<id> and git/<id>.git
// (the jar stays cached).
func removeInstance(iid string) {
	checkID(iid)
	stopInstance(iid)
	pgEnsure()
	logf("Dropping database %s", instanceDBName(iid))
	pgQuery(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, instanceDBName(iid)), "")
	os.RemoveAll(instanceDir(iid))
	os.RemoveAll(filepath.Join(HOME, "git/"+iid+".git"))
	mitmChanged()
	logf("metabase-%s removed", iid)
}

// execJar runs jar (the instance's own when "") with the instance's env.
func execJar(iid, jar string, args []string) {
	if jar == "" {
		jar = resolveJar(iid)
	}
	pgEnsure()
	ensureDB(instanceDBName(iid))
	java := tool("java", "")
	argv := append([]string{java}, JAVA_OPTS...)
	argv = append(argv, "-jar", jar)
	argv = append(argv, args...)
	execReplace(argv, envWith(instanceEnv(iid)))
}
