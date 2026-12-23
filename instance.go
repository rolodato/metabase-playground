package main

// --- instances -----------------------------------------------------------------

import (
	"archive/zip"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	instMajorRE   = regexp.MustCompile(`^v[01]\.(\d+)`)
	instVersionRE = regexp.MustCompile(`^v[01]\.\d+\.\d+(\.\d+)?(-[\w.]+)?$`)
	instPropsRE   = regexp.MustCompile(`(?m)^(\w+)=(\S+)`)
	instSplitRE   = regexp.MustCompile(`[.-]`)
)

// isDev reports a dev instance: instances/<id>/worktree names the Metabase checkout it is built from.
func isDev(iid string) bool {
	return DEV_ID_RE.MatchString(iid) && exists(filepath.Join(HOME, "instances/"+iid+"/worktree"))
}

func validID(iid string) bool {
	return ID_RE.MatchString(iid) || isDev(iid)
}

func checkID(iid string) {
	if validID(iid) {
		return
	}
	hint := ""
	if !ID_RE.MatchString(iid) && DEV_ID_RE.MatchString(iid) {
		hint = fmt.Sprintf(" (no dev instance of that name; create one with: mbp dev <worktree> --as %s)", iid)
	}
	fail("invalid instance id: %s%s", iid, hint)
}

// instancePort hashes the id into the 4000+ range;
// changing the "mbp-" seed moves every instance's port.
func instancePort(iid string) int {
	off := int(posixCksum([]byte("mbp-"+iid))%900) + 100
	return 4000 + off
}

// replPort is the socket REPL port of a dev instance, in the 5000+ range alongside the 4000+ backend ports.
func replPort(iid string) int {
	app := instancePort(iid)
	return 5000 + app - 4000
}

// replOn reports the socket REPL enabled for this instance (marker file instances/<id>/repl). Off by default: it runs
// whatever it is sent, with no login, and skips what it cannot parse, so even a web page's POST could carry code to it.
func replOn(iid string) bool { return isDev(iid) && exists(filepath.Join(instanceDir(iid), "repl")) }

func setRepl(iid string, on bool) {
	if !isDev(iid) {
		fail("%s is not a dev instance; only those have a socket REPL", iid)
	}
	m := filepath.Join(instanceDir(iid), "repl")
	if on {
		writeFile(m, "")
	} else if exists(m) {
		must(os.Remove(m))
	}
	logf("metabase-%s REPL %s (takes effect on next start)", iid, map[bool]string{true: "on", false: "off"}[on])
}

// replJavaOpts starts a Clojure socket REPL on a dev instance that has it on, so a backend edit is a `load-file` against the
// running JVM instead of a ~150 s jar rebuild and a restart. `clojure.core.server` ships with Clojure, so this is
// only a JVM flag: no classpath change, which is deliberate. Putting the worktree's dirs on the classpath would
// make Clojure load namespaces from source instead of the jar's AOT classes whenever a file looks newer.
// `load-file` takes a path, not a classpath entry, so it does not need that.
//
// Reload an edited namespace (no restart, no rebuild):
//
//	nc localhost <port>      # or: clojure -M -e "(require 'clojure.core.server)" ... any socket-REPL client
//	(load-file "<worktree>/src/metabase/foo.clj")
//
// Startup-captured state does not change this way: Quartz job instances, the built route handler, connection pools
// and `defsetting` registrations still need `mbp <id> build` and a restart.
func replJavaOpts(iid string) []string {
	if !replOn(iid) {
		return nil
	}
	return []string{fmt.Sprintf("-Dclojure.server.repl={:port %d :accept clojure.core.server/repl}", replPort(iid))}
}

// instanceCreated is when the instance was first started: session-secret is written once, and `mbp rm` deletes it. Zero
// before the first start. Mail and traces outlive an instance, so the links to them start here.
func instanceCreated(iid string) time.Time {
	return mtime(filepath.Join(instanceDir(iid), "session-secret"))
}

// jaegerURL is Jaeger's search page filtered on this instance's service name (metabase-<id>), from its creation on. Filter
// further there with tags, e.g. db.name=<dbname> or db.statement=...; Metabase's own spans (wrap-trace) are exported too.
func jaegerURL(iid string) string {
	// Jaeger refuses a start without an end; one in the future lets a reload of the page show new traces
	return fmt.Sprintf("https://jaeger.%s/search?service=%s&lookback=custom&start=%d&end=%d&limit=500",
		uiHost(), url.QueryEscape("metabase-"+iid), tracesSince(iid).UnixMicro(), time.Now().Add(24*time.Hour).UnixMicro())
}

// tracesSince is the start of what Jaeger has of this instance: its creation, or the TTL in jaegerEnsure when that is later.
func tracesSince(iid string) time.Time {
	since := time.Now().Add(-72 * time.Hour)
	if c := instanceCreated(iid); c.After(since) {
		return c
	}
	return since
}

func mailFrom(iid string) string { return iid + "@" + DOMAIN }

func mailURL(iid string) string {
	q := "from:" + mailFrom(iid)
	if c := instanceCreated(iid); !c.IsZero() {
		q += " after:" + c.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("https://mailpit.%s/search?q=%s", uiHost(), url.QueryEscape(q))
}

// profiling reports OpenTelemetry tracing enabled for this instance (marker file instances/<id>/otel).
func profiling(iid string) bool {
	return exists(filepath.Join(instanceDir(iid), "otel"))
}

func setProfiling(iid string, on bool) {
	checkID(iid)
	m := filepath.Join(instanceDir(iid), "otel")
	if on {
		mkdirAll(instanceDir(iid))
		writeFile(m, "")
	} else if exists(m) {
		os.Remove(m) // traces already in Jaeger stay until their TTL
	}
	state := "off"
	if on {
		state = "on"
	}
	logf("metabase-%s tracing %s (takes effect on next start)", iid, state)
}

// otelArgs are the JVM args to attach the OpenTelemetry Java agent, exporting to the shared Jaeger. Empty when
// tracing is off. The agent adds what Metabase's own spans lack: a span per JDBC statement with the SQL text
// (sanitizer off), pool checkouts, outbound HTTP, Quartz. Its API bridge is disabled: with it on, Metabase's
// own-SDK spans (api.request, qp.*, task.*, ...) become no-ops and never reach Jaeger; with it off both SDKs export
// side by side, and a request carrying the frontend's traceparent lands both trees in one trace (the agent's server
// span and Metabase's api.request are then two roots of the same trace).
func otelArgs(iid string) []string {
	if !profiling(iid) {
		return nil
	}
	return []string{
		"-javaagent:" + tool("otel", "opentelemetry-javaagent.jar"),
		"-Dotel.service.name=metabase-" + iid,
		"-Dotel.exporter.otlp.protocol=http/protobuf",
		fmt.Sprintf("-Dotel.exporter.otlp.endpoint=http://127.0.0.1:%d", OTLP_HTTP),
		"-Dotel.metrics.exporter=none", "-Dotel.logs.exporter=none", // Jaeger stores traces only
		"-Dotel.instrumentation.opentelemetry-api.enabled=false",            // leave Metabase's own SDK alone (see above)
		"-Dotel.instrumentation.common.db.query-sanitization.enabled=false", // keep literal values in db.statement
		"-Dotel.instrumentation.jdbc-datasource.enabled=true",               // a span per DataSource.getConnection (pool checkout)
		"-Dotel.instrumentation.jdbc.experimental.transaction.enabled=true", // a span per COMMIT and ROLLBACK
		// Metabase serves requests through Jetty 12's ee9 servlet layer, which the agent's jetty-12 (core Handler) and
		// servlet instrumentations do not cover: the request span's scope has closed by the time the ee9 chain runs, so
		// JDBC spans would be orphan roots. A span around ee9's HttpChannel.handle re-opens a context on that thread.
		"-Dotel.instrumentation.methods.include=org.eclipse.jetty.ee9.nested.HttpChannel[handle]",
	}
}

func instanceDir(iid string) string { return filepath.Join(HOME, "instances/"+iid) }

func instanceDBName(iid string) string { return "metabase_" + strings.ReplaceAll(iid, "-", "_") }

func instanceMajor(iid string) int {
	if isDev(iid) { // from the jar's version.properties (v1.57.0-SNAPSHOT -> 57); the jar must exist
		m := instMajorRE.FindStringSubmatch(jarProps(devJar(iid))["tag"])
		if m == nil {
			fail("%s has no jar yet; build it with: mbp %s build", iid, iid)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	n, _ := strconv.Atoi(strings.Split(iid, "-")[0])
	return n
}

func instanceURL(iid string) string { return fmt.Sprintf("https://%s.%s", iid, uiHost()) }

func instanceRoute(iid string) string { return "mbp-" + iid }

func editionOf(version string) string {
	if strings.HasPrefix(version, "v1.") {
		return "ee"
	}
	return "oss"
}

func majorOf(version string) int {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(parts[1])
	return n
}

// versionKey is a sort key for a version string; compare two with slices.Compare.
func versionKey(v string) []int {
	out := []int{}
	for _, x := range instSplitRE.Split(strings.TrimLeft(v, "v"), -1) {
		n, err := strconv.Atoi(x)
		if err != nil {
			n = -1
		}
		out = append(out, n)
	}
	return out
}

// jar path -> (mtime, version.properties); opening an 800 MB zip costs ~0.5 s, and only a dev jar ever changes.
// The UI's request goroutines read this while a job writes it, so it is behind a mutex.
var (
	jarPropsMu    sync.Mutex
	jarPropsCache = map[string]jarPropsEntry{}
)

type jarPropsEntry struct {
	mtime int64
	props map[string]string
}

// jarProps returns `hash`, `tag`, `date` from version.properties inside `jar`; empty when the jar is missing.
func jarProps(jar string) map[string]string {
	if jar == "" || !exists(jar) {
		return map[string]string{}
	}
	mt := mtime(jar).UnixNano()
	jarPropsMu.Lock()
	defer jarPropsMu.Unlock()
	if e, ok := jarPropsCache[jar]; ok && e.mtime == mt {
		return e.props
	}
	z := must1(zip.OpenReader(jar))
	defer z.Close()
	f := must1(z.Open("version.properties"))
	defer f.Close()
	text := string(must1(io.ReadAll(f)))
	props := map[string]string{}
	for _, m := range instPropsRE.FindAllStringSubmatch(text, -1) {
		props[m[1]] = m[2]
	}
	jarPropsCache[jar] = jarPropsEntry{mt, props}
	return props
}

// jarPropsForget drops a jar's cached version.properties (a dev build replaces the jar in place).
func jarPropsForget(jar string) {
	jarPropsMu.Lock()
	delete(jarPropsCache, jar)
	jarPropsMu.Unlock()
}

// instanceVersion is the pinned version from instances/<id>/version. It infers the latest downloaded
// jar of the id's major when the file is missing; "" if nothing is downloaded. A dev instance has no version:
// its label is the branch and hash of its worktree.
func instanceVersion(iid string, create bool) string {
	if isDev(iid) {
		return devLabel(iid)
	}
	vf := filepath.Join(instanceDir(iid), "version")
	if exists(vf) {
		return strings.TrimSpace(readFile(vf))
	}
	major := instanceMajor(iid)
	cands := []string{}
	for _, j := range jars() {
		if j.Major == major && j.Ready {
			cands = append(cands, j.Version)
		}
	}
	slices.SortFunc(cands, func(a, b string) int { return slices.Compare(versionKey(a), versionKey(b)) })
	version := ""
	if len(cands) > 0 {
		version = cands[len(cands)-1]
	} else if create {
		version = latestVersion(major, "ee")
	}
	// Only a create pins: a read (the dashboard's poll) racing removeInstance's RemoveAll would recreate the dir.
	if version != "" && create {
		pinVersion(iid, version)
	}
	return version
}

func pinVersion(iid, version string) {
	checkID(iid)
	if isDev(iid) {
		fail("%s is a dev instance built from %s; it has no version to pin", iid, worktreeOf(iid))
	}
	if !instVersionRE.MatchString(version) {
		fail("bad version %q (expected like v1.65.8 or v1.66.0.6-beta)", version)
	}
	mkdirAll(filepath.Join(instanceDir(iid), "plugins"))
	writeFile(filepath.Join(instanceDir(iid), "version"), version+"\n")
	logf("metabase-%s pinned to %s", iid, version)
}

// instanceJar is the jar an instance runs, whether or not it exists yet (no download, no build).
func instanceJar(iid string) string {
	if isDev(iid) {
		return devJar(iid)
	}
	version := instanceVersion(iid, false)
	if version == "" {
		return ""
	}
	return filepath.Join(HOME, "jars/"+version+".jar")
}

func resolveJar(iid string) string {
	if isDev(iid) {
		devBuild(iid, false) // rebuilds when the code is newer than the jar
		return devJar(iid)
	}
	version := instanceVersion(iid, true)
	if version == "" {
		fail("no published Metabase version found for major %d", instanceMajor(iid))
	}
	j := filepath.Join(HOME, "jars/"+version+".jar")
	if !exists(j) {
		downloadJar(version, "ee") // jars are a cache; fetch on demand
	}
	return j
}

// portPID is the pid of the process listening on `port`, or 0. lsof on mac/linux, netstat on Windows.
func portPID(port int) int {
	if runtime.GOOS == "windows" {
		out, _ := exec.Command("netstat", "-ano", "-p", "tcp").Output()
		m := regexp.MustCompile(fmt.Sprintf(`:%d\s+\S+\s+LISTENING\s+(\d+)`, port)).FindStringSubmatch(string(out))
		if m == nil {
			return 0
		}
		pid, _ := strconv.Atoi(m[1])
		return pid
	}
	out, _ := exec.Command("lsof", "-ti", fmt.Sprintf("tcp:%d", port), "-sTCP:LISTEN").Output()
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0
	}
	pid, _ := strconv.Atoi(fields[0])
	return pid
}

func instancePID(iid string) int {
	pidf := filepath.Join(instanceDir(iid), "metabase.pid")
	pid := readPid(pidf)
	if pid == 0 {
		// Stale or missing pid file (a duplicate start that lost the port bind overwrote it): recover
		// the pid from the port owner, so start never spawns a second JVM and stop kills the right one.
		app := instancePort(iid)
		pid = portPID(app)
		if pid != 0 {
			writeFile(pidf, strconv.Itoa(pid))
		}
	}
	return pid
}
