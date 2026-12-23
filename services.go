package main

// mailpit / otelcol / jaeger / git — the shared services the instances need.

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mailpitEnsure starts mailpit unless it runs, and returns once it answers (or after 10 s).
func mailpitEnsure() {
	defer lock("mailpit")() // a second mailpit would lose the port and overwrite the pidfile
	if portInUse(MAIL_WEB) {
		return
	}
	logf("Starting mailpit (smtp:%d web:%d)", MAIL_SMTP, MAIL_WEB)
	spawn([]string{tool("mailpit", ""), "--smtp", fmt.Sprintf("127.0.0.1:%d", MAIL_SMTP),
		"--listen", fmt.Sprintf("127.0.0.1:%d", MAIL_WEB), "--ui-auth-file", basicAuthFile(), "--database", filepath.Join(HOME, "mailpit.db")},
		filepath.Join(HOME, "mailpit.log"), filepath.Join(HOME, "mailpit.pid"), nil, "")
	for end := time.Now().Add(10 * time.Second); !portInUse(MAIL_WEB) && time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
	}
}

func mailpitStop() {
	killPidfile(filepath.Join(HOME, "mailpit.pid"), 0)
}

// otelcolEnsure starts one otelcol-contrib in front of Jaeger: it receives on OTLP_HTTP, names the Java
// agent's HTTP server spans "<method> <path>" (the agent names them by route, and Jetty/Compojure report
// none, so Jaeger showed just "GET"), and forwards to Jaeger on OTLP_HTTP + 1. Jaeger's own collector has
// no span-renaming processor (`jaeger components`).
func otelcolEnsure() {
	if portInUse(OTLP_HTTP) {
		return
	}
	mkdirAll(JAEGER_DIR)
	writeFile(filepath.Join(JAEGER_DIR, "otelcol.yaml"), fmt.Sprintf(`receivers:
  otlp:
    protocols:
      http: {endpoint: 127.0.0.1:%d}
processors:
  span:  # only spans with both attributes are renamed: the agent's server spans (GET -> GET /api/card/1).
    name:
      from_attributes: [http.request.method, url.path]
      separator: " "
  span/mb:  # Metabase's own api.request root (http.method + http.url) -> "GET /api/card/1", so Jaeger's trace list shows the route
    name:
      from_attributes: [http.method, http.url]
      separator: " "
  transform:  # mbp.id = instance name ("metabase-66" -> "66"), so Jaeger's link patterns (jaegerEnsure) can build instance URLs
    trace_statements:
      - context: resource
        statements:
          - set(attributes["mbp.id"], attributes["service.name"])
          - replace_pattern(attributes["mbp.id"], "^metabase-", "")
      - context: span
        statements:
          - set(attributes["http.method"], ConvertCase(attributes["http.method"], "upper")) where attributes["http.method"] != nil
exporters:
  otlp_http: {endpoint: http://127.0.0.1:%d}
service:
  pipelines:
    traces: {receivers: [otlp], processors: [transform, span, span/mb], exporters: [otlp_http]}
  telemetry:
    metrics: {level: none}
    logs: {level: warn}
`, OTLP_HTTP, OTLP_HTTP+1))
	logf("Starting otelcol (otlp:%d -> jaeger:%d)", OTLP_HTTP, OTLP_HTTP+1)
	spawn([]string{tool("otelcol", "otelcol-contrib"), "--config", filepath.Join(JAEGER_DIR, "otelcol.yaml")},
		filepath.Join(JAEGER_DIR, "otelcol.log"), filepath.Join(JAEGER_DIR, "otelcol.pid"), nil, "")
}

// jaegerLink is one entry of Jaeger's ui.json linkPatterns.
type jaegerLink struct {
	Type string `json:"type"`
	Key  string `json:"key"`
	URL  string `json:"url"`
	Text string `json:"text"`
}

// jaegerEnsure starts one Jaeger v2 for all instances: OTLP/HTTP in (from otelcolEnsure's collector),
// Badger on disk (3-day TTL), UI at https://jaeger.metabase.localhost. Config is rewritten on every start
// so port/path changes apply.
func jaegerEnsure() {
	defer lock("jaeger")() // a second one would lose the port (and Badger's directory lock) and overwrite the pidfile
	jaegerStart()
}

// jaegerStart is jaegerEnsure for a caller that has the lock. It returns once both answer, so the next holder sees them.
func jaegerStart() {
	otelcolEnsure()
	if portInUse(JAEGER_UI) {
		return
	}
	mkdirAll(JAEGER_DIR)
	writeFile(filepath.Join(JAEGER_DIR, "config.yaml"), fmt.Sprintf(`service:
  extensions: [basicauth, jaeger_storage, jaeger_query]
  pipelines:
    traces:
      receivers: [otlp]
      processors: [filter, tail_sampling, batch]
      exporters: [jaeger_storage_exporter]
  telemetry:
    metrics: {level: none}
    traces: {level: none}
    logs: {level: warn}
extensions:
  basicauth:
    htpasswd: {file: '%s'}
  jaeger_query:
    http: {endpoint: 127.0.0.1:%d, auth: {authenticator: basicauth}}
    grpc: {endpoint: 127.0.0.1:%d, auth: {authenticator: basicauth}}
    storage: {traces: badger}
    ui: {config_file: %s}
  jaeger_storage:
    backends:
      badger:
        badger:
          directories: {keys: %s, values: %s}
          ephemeral: false
          ttl: {spans: 72h}
receivers:
  otlp:
    protocols:
      http: {endpoint: 127.0.0.1:%d}  # from the otelcol in front (otelcolEnsure)
processors:
  batch: {}
  filter:
    traces:
      span:
        - 'attributes["db.statement"] == "DISCARD ALL;"'  # c3p0 pool maintenance on its helper threads
        # A JDBC span on the app DB (metabase_<name>) with no parent is the Quartz scheduler polling QRTZ_* or a pool checkout
        # on a helper thread: hundreds per minute, one span each. Not so for other databases: sync runs its warehouse
        # queries on worker threads, where the agent has no parent, and these spans are the only ones with the SQL.
        - 'IsRootSpan() and instrumentation_scope.name == "io.opentelemetry.jdbc" and (attributes["db.system"] == nil or (attributes["db.name"] != nil and IsMatch(attributes["db.name"], "^metabase_")))'
        # Metabase opens api.request only for /api/*; for /livez, /readyz (the health polls) the session middleware's
        # span is a root on its own, in a separate trace from the agent's server span (API bridge off), so the
        # tail_sampling url.path rule never sees it.
        - 'IsRootSpan() and name == "db-app.session-lookup"'
        # the agent tracing Metabase's own span export (okhttp POST to this receiver every few seconds)
        - 'attributes["url.full"] == "http://127.0.0.1:%d/v1/traces"' 
  tail_sampling:  # drop whole traces (server span + its children) of the health polls mbp and the dashboard make
    decision_wait: 5s
    policies:
      - name: drop-health-polls
        type: drop
        drop:
          drop_sub_policy:
            - {name: health-paths, type: string_attribute, string_attribute: {key: url.path, values: ['^/(livez|readyz|api/health)$'], enabled_regex_matching: true}}
      - {name: keep-the-rest, type: always_sample}
exporters:
  jaeger_storage_exporter: {trace_storage: badger}
`, basicAuthFile(), JAEGER_UI, JAEGER_UI-1, filepath.Join(JAEGER_DIR, "ui.json"), filepath.Join(JAEGER_DIR, "badger"), filepath.Join(JAEGER_DIR, "badger"), OTLP_HTTP+1, OTLP_HTTP))
	// Link patterns: a span tag becomes a link into the instance (#{mbp.id} is the resource attribute otelcolEnsure adds).
	// Shown as a link icon next to the tag in the span detail; `text` is its tooltip.
	mb := "https://#{mbp.id}." + uiHost()
	src := "https://" + uiHost() + "/src/#{mbp.id}/#{code.file.path}" // mbp serve redirects to GitHub at the jar's build hash
	links := []jaegerLink{
		{"process", "service.name", mb, "open this instance"},
		// task.name is the Quartz job class (RunTrackingReaper); the tasks list filters on task_history names (sync-fields),
		// which are the sync.step values. So jobs go to the Jobs tab and sync steps to the filtered tasks list.
		{"tags", "task.name", mb + "/admin/tools/jobs", "Quartz jobs of this instance (Admin > Tools > Jobs)"},
		{"tags", "sync.step", mb + "/admin/tools/tasks?task=#{sync.step}", "task history of #{sync.step} (Admin > Tools > Tasks)"},
		{"tags", "http.url", mb + "#{http.url}", "open this API route on the instance"},
		{"tags", "db.id", mb + "/admin/databases/#{db.id}", "database #{db.id} in Admin > Databases"},
		{"tags", "collection.id", mb + "/collection/#{collection.id}", "open collection #{collection.id}"},
		{"tags", "queries.id", mb + "/question/#{queries.id}", "open card #{queries.id}"},
		{"tags", "code.file.path", src + "?fn=#{code.function.name}", "this function on GitHub at the instance's build commit"},
		{"tags", "code.line.number", src + "?L=#{code.line.number}", "this line on GitHub at the instance's build commit"},
	}
	writeFile(filepath.Join(JAEGER_DIR, "ui.json"), string(must1(json.MarshalIndent(
		map[string]any{"linkPatterns": links, "menu": []map[string]string{ // replaces Jaeger's own menu, which is only "About"
			{"label": "Explore a Metabase instance", "url": "https://" + uiHost() + "/traces", "anchorTarget": "_self"}}}, "", " "))))
	logf("Starting jaeger (ui:%d otlp:%d)", JAEGER_UI, OTLP_HTTP+1)
	spawn([]string{tool("jaeger", ""), "--config", filepath.Join(JAEGER_DIR, "config.yaml")},
		filepath.Join(JAEGER_DIR, "jaeger.log"), filepath.Join(JAEGER_DIR, "jaeger.pid"), nil, "")
	for end := time.Now().Add(10 * time.Second); !portInUse(JAEGER_UI) || !portInUse(OTLP_HTTP); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			warnf("Jaeger or its otelcol does not answer yet, see the logs in %s", JAEGER_DIR)
			return
		}
	}
}

// jaegerPurge deletes the traces of every instance: they share one store, and Jaeger has no API to delete from it.
// The otelcol keeps running, so the instances can go on exporting: it sends again what Jaeger misses.
func jaegerPurge() {
	defer lock("jaeger")()
	running := portInUse(JAEGER_UI)
	killPidfile(filepath.Join(JAEGER_DIR, "jaeger.pid"), time.Second) // a clean stop takes ~20 s, to save what we delete next
	for i := 0; i < 20 && portInUse(JAEGER_UI); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if portInUse(JAEGER_UI) {
		fail("a Jaeger that mbp did not start uses port %d; nothing was deleted", JAEGER_UI)
	}
	must(os.RemoveAll(filepath.Join(JAEGER_DIR, "badger")))
	logf("Deleted all traces")
	if !running {
		return
	}
	jaegerStart()
	if !portInUse(JAEGER_UI) {
		fail("Jaeger did not start again; see %s", filepath.Join(JAEGER_DIR, "jaeger.log"))
	}
}

func jaegerStop() {
	killPidfile(filepath.Join(JAEGER_DIR, "jaeger.pid"), 0)
	killPidfile(filepath.Join(JAEGER_DIR, "otelcol.pid"), 0)
}

// gitObject writes a loose object into the bare repo d, and returns its id.
func gitObject(d, kind, body string) string {
	raw := fmt.Sprintf("%s %d\x00%s", kind, len(body), body)
	id := fmt.Sprintf("%x", sha1.Sum([]byte(raw)))
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	must1(io.WriteString(w, raw))
	must(w.Close())
	mkdirAll(filepath.Join(d, "objects", id[:2]))
	writeFile(filepath.Join(d, "objects", id[:2], id[2:]), z.String())
	return id
}

// gitRepo is the bare repo git/<name>.git with an initial empty commit on main, the remote-sync target for
// instance <name>. Metabase clones it through JGit's file:// transport: no server, no token, any OS. Written by hand, so
// that mbp does not need git.
func gitRepo(iid string) string {
	d := filepath.Join(HOME, "git/"+iid+".git")
	if !exists(filepath.Join(d, "HEAD")) {
		logf("Creating bare git repo %s", d)
		who := fmt.Sprintf("mbp <mbp@example.com> %d +0000", time.Now().Unix())
		commit := gitObject(d, "commit", fmt.Sprintf("tree %s\nauthor %s\ncommitter %s\n\ninit\n", gitObject(d, "tree", ""), who, who))
		mkdirAll(filepath.Join(d, "refs/heads"))
		writeFile(filepath.Join(d, "refs/heads/main"), commit+"\n")
		writeFile(filepath.Join(d, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
		writeFile(filepath.Join(d, "HEAD"), "ref: refs/heads/main\n") // last: it marks the repo as complete
	}
	return d
}

// selftestGitRepo checks the object encoding against the id that git gives the empty tree.
func selftestGitRepo() {
	d := must1(os.MkdirTemp("", "mbp-git"))
	defer os.RemoveAll(d)
	if id := gitObject(d, "tree", ""); id != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		fail("git: the empty tree is %s", id)
	}
}

func gitURL(iid string) string {
	return fileURL(gitRepo(iid))
}

// fileURL is file:///Users/... or file:///C:/...: a Windows path has backslashes and no leading slash,
// and without that slash the drive letter would be read as the host.
func fileURL(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}
