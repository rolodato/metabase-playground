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

// RESERVED are the names whose hostname, Caddy route ("mbp-<name>") or log name is mbp's own.
var RESERVED = set("jwt", "mailpit", "jaeger", "mitm", "ui", "catchall", "loopback", "pg", "otelcol", "mbp")

// maxName keeps instanceDBName within the 63 bytes that Postgres silently cuts a name to, and the hostname
// sdk-api-<name> within the 63 of a DNS label.
const maxName = 54

func validName(iid string) bool {
	return NAME_RE.MatchString(iid) && len(iid) <= maxName && !RESERVED[iid] &&
		!strings.HasPrefix(iid, "sdk-") && !strings.HasPrefix(iid, "api-") // sdk-<name> and sdk-api-<name> are hostnames
}

func checkName(iid string) {
	if !validName(iid) {
		fail("invalid instance name: %q (lowercase letters, digits and single hyphens, at most %d; some names are reserved)", iid, maxName)
	}
}

// instanceExists is whether the instance was created: its directory alone can also hold a token saved before that.
func instanceExists(iid string) bool {
	return validName(iid) && exists(filepath.Join(instanceDir(iid), "version"))
}

// instancePort hashes the name into the 4000+ range;
// changing the "mbp-" seed moves every instance's port.
func instancePort(iid string) int {
	off := int(posixCksum([]byte("mbp-"+iid))%900) + 100
	return 4000 + off
}

// instanceCreated is when the instance was first started: session-secret is written once, and `mbp rm` deletes it. Zero
// before the first start. Mail and traces outlive an instance, so the links to them start here.
func instanceCreated(iid string) time.Time {
	return mtime(filepath.Join(instanceDir(iid), "session-secret"))
}

// jaegerURL is Jaeger's search page filtered on this instance's service name (metabase-<name>), from its creation on. Filter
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

func mailURL(iid string) string {
	q := "from:" + iid + "@" // not the domain: config.yml can have another one
	if c := instanceCreated(iid); !c.IsZero() {
		q += " after:" + c.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("https://mailpit.%s/search?q=%s", uiHost(), url.QueryEscape(q))
}

// profiling reports OpenTelemetry tracing enabled for this instance (marker file instances/<name>/otel).
func profiling(iid string) bool {
	return exists(filepath.Join(instanceDir(iid), "otel"))
}

func setProfiling(iid string, on bool) {
	checkName(iid)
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
	logf("metabase-%s tracing %s", iid, state)
	if instancePID(iid) != 0 {
		stopInstance(iid)
		startInstance(iid, false)
	}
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
	return majorOf(instanceVersion(iid))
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

// jar path -> (mtime, version.properties); opening an 800 MB zip costs ~0.5 s.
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

// instanceVersion is the pinned version from instances/<name>/version, "" for an instance that does not exist.
func instanceVersion(iid string) string {
	if !instanceExists(iid) {
		return ""
	}
	return strings.TrimSpace(readFile(filepath.Join(instanceDir(iid), "version")))
}

// pinVersion sets the version of an instance, and so creates it when it does not exist.
func pinVersion(iid, version string) {
	checkName(iid)
	if !instVersionRE.MatchString(version) {
		fail("bad version %q (expected like v1.65.8 or v1.66.0.6-beta)", version)
	}
	if !instanceExists(iid) {
		for _, other := range instanceNames() { // two names can hash to one port
			if other != iid && instancePort(other) == instancePort(iid) {
				fail("%s would use the same port as %s; choose another name", iid, other)
			}
		}
	}
	mkdirAll(filepath.Join(instanceDir(iid), "plugins"))
	writeFile(filepath.Join(instanceDir(iid), "version"), version+"\n")
	logf("metabase-%s pinned to %s", iid, version)
}

// instanceJar is the jar an instance runs, whether or not it exists yet (no download).
func instanceJar(iid string) string {
	version := instanceVersion(iid)
	if version == "" {
		return ""
	}
	return filepath.Join(HOME, "jars/"+version+".jar")
}

func resolveJar(iid string) string {
	version := instanceVersion(iid)
	if version == "" {
		fail("no instance %s; to create it: mbp start <version> -n %s", iid, iid)
	}
	j := filepath.Join(HOME, "jars/"+version+".jar")
	if !exists(j) {
		downloadJar(version) // jars are a cache; fetch on demand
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
