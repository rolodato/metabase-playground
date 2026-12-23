package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// --- status ----------------------------------------------------------------------

// humanEtime turns a ps etime '[[dd-]hh:]mm:ss' into '1d 2h' / '3h 21m' / '21m 2s'
// (the two largest units).
func humanEtime(etime string) string {
	days, rest := "", etime
	if i := strings.LastIndex(etime, "-"); i >= 0 {
		days, rest = etime[:i], etime[i+1:]
	}
	fields := []int{atoi0(days)}
	for i := 0; i < 3-strings.Count(rest, ":")-1; i++ {
		fields = append(fields, 0)
	}
	for _, x := range strings.Split(rest, ":") {
		fields = append(fields, atoi0(x))
	}
	var parts []string
	for i, u := range "dhms" {
		if i < len(fields) && fields[i] != 0 {
			parts = append(parts, strconv.Itoa(fields[i])+string(u))
		}
	}
	if len(parts) == 0 {
		return "0s"
	}
	if len(parts) > 2 {
		parts = parts[:2]
	}
	return strings.Join(parts, " ")
}

func atoi0(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// Instance is one row of `mbp ls` and the dashboard. Its JSON keys are the field names, as with `go list -json`,
// and the same names are what -f templates and the dashboard JS use.
type Instance struct {
	ID, Version string
	Dev         bool
	PID, Port   int
	URL         string
	Healthy     bool
	Stopping    bool
	Profiling   bool
	JaegerURL   string
	Mitm        bool
	MitmURL     string
	MailURL     string
	SDK         bool
	SDKURL      string
	GitRepo     string
	Worktree    string `json:",omitempty"` // dev instances only
	RSSMB       int    `json:",omitempty"` // only while running, and not on Windows
	Uptime      string `json:",omitempty"`
}

// Service is one of the shared services in the dashboard and `mbp status`.
type Service struct {
	Name    string
	Running bool
	URL     string
}

// psInfo is a process's resident size in MB and its uptime, zero when they are not available.
// ponytail: Windows gets nothing rather than a tasklist/wmic parser or a gopsutil dependency.
func psInfo(pid int) (rssMB int, uptime string) {
	if runtime.GOOS == "windows" {
		return 0, ""
	}
	out, err := exec.Command("ps", "-o", "rss=,etime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, ""
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, ""
	}
	return atoi0(f[0]) >> 10, humanEtime(f[1])
}

func instancesList() []Instance {
	out := []Instance{}
	d := filepath.Join(HOME, "instances")
	ents, err := os.ReadDir(d)
	if err != nil {
		return out
	}
	var ids []string
	for _, e := range ents {
		ids = append(ids, e.Name())
	}
	sort.SliceStable(ids, func(a, b int) bool { // release instances first, then dev, each by name
		da, db := isDev(ids[a]), isDev(ids[b])
		if da != db {
			return !da
		}
		return ids[a] < ids[b]
	})
	// One row costs several subprocesses (lsof, ps, and for a dev instance five git calls, of which
	// `status --untracked-files=all` on the Metabase worktree is ~0.3 s), so build them concurrently:
	// the dashboard polls this and serial rows made it ~1 s.
	rows := make([]*Instance, len(ids))
	var wg sync.WaitGroup
	for i, iid := range ids {
		if !validID(iid) {
			continue
		}
		wg.Add(1)
		go func(i int, iid string) {
			defer wg.Done()
			// A panic in a goroutine never reaches recoverErr in main, so one unbuildable row
			// would kill `mbp ls` and every /api/state poll with a bare stack trace. Degrade to
			// a row that names the problem: an instance you cannot see is one you cannot rm.
			if err := catch(func() { r := instanceRow(iid); rows[i] = &r }); err != nil {
				// one line: an embedded newline would break the column alignment
				r := instanceRowStub(iid, "error: "+strings.Join(strings.Fields(err.Error()), " "))
				rows[i] = &r
			}
		}(i, iid)
	}
	wg.Wait()
	for _, row := range rows {
		if row != nil {
			out = append(out, *row)
		}
	}
	return out
}

// instanceRow is one dashboard/`ls` row. It costs several subprocesses and can fail
// outright (a dev instance whose worktree is gone), so instancesList calls it under catch().
func instanceRow(iid string) Instance {
	row := instanceRowStub(iid, instanceVersion(iid, false))
	if row.Dev { // here, not in the stub: it reads a file
		row.Worktree = worktreeOf(iid)
	}
	row.PID = instancePID(iid)
	row.Stopping = stopping(iid, row.PID)
	row.Healthy = healthOf(iid) && row.PID != 0 && !row.Stopping // HEALTH is up to 5 s old
	row.Profiling = profiling(iid)
	row.JaegerURL = jaegerURL(iid)
	row.Mitm, row.MitmURL = mitmOn(iid), mitmURL(iid)
	row.MailURL = mailURL(iid)
	row.SDK = sdkRunning(iid)
	row.SDKURL = sdkOrigin(iid)
	if row.PID != 0 {
		row.RSSMB, row.Uptime = psInfo(row.PID)
	}
	return row
}

// instanceRowStub is a row built only from pure string/hash work that cannot fail. The fallback when instanceRow does.
func instanceRowStub(iid, version string) Instance {
	app := instancePort(iid)
	return Instance{ID: iid, Version: version, Dev: isDev(iid), Port: app, URL: instanceURL(iid),
		GitRepo: filepath.Join(HOME, "git/"+iid+".git")}
}

func stateServices() []Service {
	out := []Service{
		{"pg", readPid(filepath.Join(PG_DATA, "postmaster.pid")) != 0, ""},
		{"mailpit", portInUse(MAIL_WEB), "https://mailpit." + uiHost()},
		{"jaeger", portInUse(JAEGER_UI), "https://jaeger." + uiHost()},
		{"caddy", caddyRunning(), ""},
	}
	if len(must1(filepath.Glob(filepath.Join(HOME, "instances/*/mitm")))) > 0 { // optional: always listed, it would look broken
		out = append(out, Service{"mitm", portInUse(MITM_WEB), "https://mitm." + uiHost()})
	}
	return out
}

// State is what the dashboard polls from /api/state.
type State struct {
	Instances []Instance
	Services  []Service
	Jars      []Jar
}

func state() State { return State{instancesList(), stateServices(), jars()} }

// Status is `mbp status --json`: the infrastructure, without the instances (that is `mbp ls`).
type Status struct {
	Home     string
	Serve    bool
	Services []Service
	Jars     []Jar
	Settings []Setting
}

// Setting is one thing a user can configure, with the value in effect. Secrets give their file, never their value.
type Setting struct {
	Name, Value string
	Source      string // "env", "file", "PATH", "download" or "default"
	Env         string `json:",omitempty"` // the variable that sets it; none: a file does
}

// settings is every setting, also those at their default. It only reads: no secret is generated, no tool downloaded.
func settings() []Setting {
	var out []Setting
	add := func(name, env, source, value string) { out = append(out, Setting{name, value, source, env}) }
	str := func(name, env, value string) {
		source := "default"
		if os.Getenv(env) != "" {
			source = "env"
		}
		add(name, env, source, value)
	}
	num := func(name, env string, value int) {
		source := "default"
		if _, err := strconv.Atoi(os.Getenv(env)); err == nil { // envInt ignores anything else
			source = "env"
		}
		add(name, env, source, strconv.Itoa(value))
	}
	path := func(p, missing string) string {
		if !exists(p) {
			return p + " (" + missing + ")"
		}
		return p
	}
	secretFile := func(name, env string) {
		if env != "" && os.Getenv(env) != "" {
			add("secret: "+name, env, "env", "(hidden)")
			return
		}
		add("secret: "+name, env, "file", path(filepath.Join(SECRETS, name), "generated on first use"))
	}

	str("state dir", "METABASE_PLAYGROUND_HOME", HOME)
	add("config template", "", "file", filepath.Join(SCRIPT_DIR, "config.yml"))
	str("java options", "JAVA_OPTS", strings.Join(JAVA_OPTS, " "))
	str("caddy admin", "CADDY_ADMIN", CADDY_ADMIN)
	if exists(HTTPS_PORT_FILE) {
		add("https port", "", "file", strconv.Itoa(httpsPort()))
	} else {
		add("https port", "", "default", "443, else the first free one from 8443")
	}
	num("web ui port", "MBP_UI_PORT", UI_PORT)
	num("postgres port", "MB_DB_PORT", PG_PORT)
	str("pg sql database", "PGDATABASE", env("PGDATABASE", "postgres"))
	num("smtp port", "MAIL_SMTP_PORT", MAIL_SMTP)
	num("mailpit port", "MAIL_WEB_PORT", MAIL_WEB)
	num("jaeger port", "MBP_JAEGER_PORT", JAEGER_UI)
	num("otlp port", "MBP_OTLP_PORT", OTLP_HTTP)
	num("mitm port", "MBP_MITM_PORT", MITM_WEB)

	secretFile("token", "")
	secretFile("api-key", "")
	secretFile("password", "")
	secretFile("jwt", "MB_JWT_SHARED_SECRET")
	secretFile("postgres", "MB_DB_PASS")
	secretFile("encryption-key", "MB_ENCRYPTION_SECRET_KEY")

	switch { // premiumToken's order; an instance's own is in instances/<id>/premium-token
	case os.Getenv("MB_PREMIUM_EMBEDDING_TOKEN") != "":
		add("premium token", "MB_PREMIUM_EMBEDDING_TOKEN", "env", "(hidden)")
	case exists(premiumFile()):
		add("premium token", "MB_PREMIUM_EMBEDDING_TOKEN", "file", premiumFile())
	default:
		add("premium token", "MB_PREMIUM_EMBEDDING_TOKEN", "default", "none: EE instances do not start (mbp token <token>)")
	}

	sdkSource := "default"
	if _, ok := os.LookupEnv("MBP_SDK_PLAYGROUND"); ok { // also when empty: that forces the upstream
		sdkSource = "env"
	}
	add("sdk playground", "MBP_SDK_PLAYGROUND", sdkSource, or(SDK_PLAYGROUND_LOCAL, SDK_PLAYGROUND_REPO+" @ "+SDK_PLAYGROUND_REF))

	for _, t := range TOOLS {
		p, source := toolLocal(t[0], t[1])
		switch {
		case p == "":
			p = TOOL_VERSIONS[t[0]] + " (downloaded on first use)"
		case source == "env":
			p = path(p, "missing")
		}
		add(t[0], "MBP_"+strings.ToUpper(t[0]), source, p)
	}
	return out
}

// selftestSettings fails when the code reads a variable that `mbp status` does not show.
func selftestSettings() {
	shown := set("MBP_CWD", "MBP_SELF", "SystemRoot", "PATH", "MBP_") // not settings; MBP_<TOOL> comes from TOOLS
	for _, s := range settings() {
		shown[s.Env] = true
	}
	read := regexp.MustCompile(`\b(?:env|envInt|os\.Getenv|os\.LookupEnv)\("(\w+)"`)
	for _, f := range must1(filepath.Glob(filepath.Join(SCRIPT_DIR, "*.go"))) { // none beside a moved binary
		for _, m := range read.FindAllStringSubmatch(readFile(f), -1) {
			if !shown[m[1]] {
				fail("%s reads %s, which is not in settings()", filepath.Base(f), m[1])
			}
		}
	}
}

// logPath maps a log name to its file, "" when there is none.
func logPath(name string) string {
	fixed := map[string]string{"pg": PG_LOG, "mailpit": filepath.Join(HOME, "mailpit.log"), "jaeger": filepath.Join(JAEGER_DIR, "jaeger.log"),
		"otelcol": filepath.Join(JAEGER_DIR, "otelcol.log"), "mitm": filepath.Join(MITM_DIR, "mitm.log"), "mbp": MBP_LOG}
	if p, ok := fixed[name]; ok {
		return p
	}
	if strings.HasPrefix(name, "sdk-") && validID(name[4:]) {
		return filepath.Join(instanceDir(name[4:]), "sdk-playground/sdk.log")
	}
	if validID(name) {
		return filepath.Join(instanceDir(name), "metabase.log")
	}
	if strings.HasPrefix(name, "build-") && validID(name[6:]) {
		return filepath.Join(instanceDir(name[6:]), "build.log")
	}
	return ""
}

// doStatus prints the infrastructure on one screen: the web UI, the
// services, the jars and the settings. Instances are `mbp ls`.
func doStatus([]string) {
	st := Status{HOME, portInUse(UI_PORT), stateServices(), jars(), settings()}
	if cliJSON {
		must(json.NewEncoder(os.Stdout).Encode(st))
		return
	}
	if cliFormat != "" { // one record
		cliOut([]Status{st}, nil)
		return
	}
	fmt.Printf("mbp    %s  https://%s  (or http://localhost:%d)\n", upDown(portInUse(UI_PORT)), uiHost(), UI_PORT)
	fmt.Printf("login  mbp ui, or the token, api-key and password files in %s\n", SECRETS)

	fmt.Println("\nservices")
	for _, s := range st.Services {
		fmt.Printf("  %-10s %-8s %s\n", s.Name, upDown(s.Running), s.URL)
	}

	var js []string
	for _, j := range st.Jars {
		v := j.Version
		if !j.Ready {
			v += " (downloading)"
		}
		js = append(js, v)
	}
	fmt.Printf("\njars  %s\n", or(strings.Join(js, ", "), "none downloaded"))

	fmt.Println("\nsettings")
	cliOut(st.Settings, func(s Setting) []string { return []string{s.Name, s.Source, or(s.Env, "-"), s.Value} })
}

func upDown(up bool) string {
	if up {
		return "running"
	}
	return "stopped"
}
