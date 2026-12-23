// traces.go — /traces/<name>: ways into Jaeger. It lists what the newest traces of an instance contain (databases, tags,
// operations), each as a link to a Jaeger search; the traces themselves are Jaeger's to show. It relies only on
// OpenTelemetry fields (scope, parent, db.*), so every Metabase word on the page comes from the data.

package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	traceSample = 2000 // the newest traces to read (~2 s)
	traceValues = 30   // values shown per tag, and operations per database
	traceOps    = 200  // operations shown per group
)

//go:embed web/traces.html
var tracesHTML string

var tracesTmpl = template.Must(template.New("traces").Parse(tracesHTML))

type span struct { // of Jaeger's answer, what traceFacets needs
	Trace, ID, Parent, Name string
	Scope                   string // the instrumentation that made it
	Tags                    map[string]string
}

// agent reports a span of the Java agent, not of the application's own instrumentation.
func (s span) agent() bool { return strings.HasPrefix(s.Scope, "io.opentelemetry.") }

// facet is a tag with its values, or a database with the operations that used it, or a group of operations.
type facet struct {
	Name, Link string
	N, More    int
	Items      []facet
}

type tracesPage struct {
	ID, Jaeger string
	IDs        []string
	Err        error
	traceIndex
}

type traceIndex struct{ DBs, Tags, Requests, Jobs, Steps []facet }

// Label is the name without Quartz's name for "no group", which every job has.
func (f facet) Label() string {
	s := f.Name
	for strings.HasPrefix(s, "DEFAULT.") {
		s = s[len("DEFAULT."):]
	}
	return s
}

// requestGroup is the start of the path of a "GET /api/card/1" (otelcolEnsure makes these names): "/api/card".
func requestGroup(op string) (string, bool) {
	_, path, ok := strings.Cut(op, " /")
	parts := strings.SplitN(path, "/", 3)
	return "/" + strings.Join(parts[:min(2, len(parts))], "/"), ok
}

type counts map[string]map[string]int

func (c counts) add(key, item string) {
	if c[key] == nil {
		c[key] = map[string]int{}
	}
	c[key][item]++
}

// facets are the most frequent items of each key.
func (c counts) facets(limit int) []facet {
	out := []facet{}
	for key, items := range c {
		f := facet{Name: key}
		for name, n := range items {
			f.N += n
			if name != "" {
				f.Items = append(f.Items, facet{Name: name, N: n})
			}
		}
		sort.Slice(f.Items, func(i, j int) bool {
			a, b := f.Items[i], f.Items[j]
			return a.N > b.N || a.N == b.N && a.Name < b.Name
		})
		f.More = max(0, len(f.Items)-limit)
		f.Items = f.Items[:len(f.Items)-f.More]
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// traceFacets finds what there is to search for. A tag is worth showing when only the application sets it: the agent's
// tags, and the namespaces that OpenTelemetry defines for every program, describe the plumbing.
func traceFacets(spans []span) (idx traceIndex) {
	byID, plumbing := map[string]span{}, map[string]bool{}
	for _, s := range spans {
		byID[s.Trace+s.ID] = s
		for k := range s.Tags {
			if ns, _, _ := strings.Cut(k, "."); s.agent() || ns == "code" || ns == "http" || ns == "thread" {
				plumbing[k] = true
			}
		}
	}
	db, tag, requests, jobs, steps := counts{}, counts{}, counts{}, counts{}, counts{}
	seen := map[string]bool{}
	for _, s := range spans {
		top := s
		for range 1000 { // a broken trace could have a loop
			p, ok := byID[top.Trace+top.Parent]
			if !ok {
				break
			}
			top = p
		}
		name := top.Name
		if top.Tags["db.system"] != "" { // SQL with no parent, from a worker thread: only the search on the database has it
			name = ""
		} else if top.ID == s.ID && !seen[s.Trace+name] { // once per trace: the agent and Metabase both have a span for a request
			seen[s.Trace+name] = true
			if group, ok := requestGroup(name); ok {
				requests.add(group, name)
			} else if strings.HasPrefix(s.Scope, "io.opentelemetry.quartz") {
				jobs.add("", name)
			} else if s.agent() {
				requests.add("no path", name) // an outbound call, for example
			} else {
				steps.add("", name)
			}
		}
		if _, sql := s.Tags["db.statement"]; sql && s.Tags["db.name"] != "" {
			db.add(s.Tags["db.name"], name)
		}
		for k, v := range s.Tags {
			if !plumbing[k] {
				tag.add(k, v)
			}
		}
	}
	idx = traceIndex{db.facets(traceValues), tag.facets(traceValues), requests.facets(traceOps), jobs.facets(traceOps), steps.facets(traceOps)}
	sort.SliceStable(idx.DBs, func(i, j int) bool { return idx.DBs[i].N < idx.DBs[j].N }) // the busiest is the application's own
	return idx
}

// jaegerGet reads Jaeger's v3 API (2.23 has no /api/services). On its 404 "No traces found", out stays empty.
func jaegerGet(path string, q url.Values, out any) error {
	req, err := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s?%s", JAEGER_UI, path, q.Encode()), nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth("mbp", secret("token"))
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("Jaeger: HTTP %d %s", resp.StatusCode, b)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func jaegerSpans(iid string, from, to time.Time) ([]span, error) {
	var out struct {
		Result struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Scope struct{ Name string }
					Spans []struct {
						TraceID, SpanID, ParentSpanID, Name string
						Attributes                          []struct {
							Key   string
							Value struct {
								StringValue *string
								IntValue    any
								BoolValue   *bool
							}
						}
					}
				}
			}
		}
	}
	err := jaegerGet("/api/v3/traces", url.Values{
		"query.service_name":   {"metabase-" + iid},
		"query.start_time_min": {from.UTC().Format(time.RFC3339)},
		"query.start_time_max": {to.UTC().Format(time.RFC3339)},
		"query.num_traces":     {fmt.Sprint(traceSample)},
		"query.search_depth":   {fmt.Sprint(traceSample)},
	}, &out)
	var spans []span
	for _, rs := range out.Result.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				tags := map[string]string{}
				for _, a := range s.Attributes {
					switch v := a.Value; {
					case v.StringValue != nil:
						tags[a.Key] = *v.StringValue
					case v.IntValue != nil:
						tags[a.Key] = fmt.Sprint(v.IntValue)
					case v.BoolValue != nil:
						tags[a.Key] = fmt.Sprint(*v.BoolValue)
					}
				}
				spans = append(spans, span{s.TraceID, s.SpanID, s.ParentSpanID, s.Name, ss.Scope.Name, tags})
			}
		}
	}
	return spans, err
}

// webTraces serves /traces/<name>, and /traces (Jaeger's menu link, which knows no instance) as the first one with traces.
func webTraces(w http.ResponseWriter, iid string) {
	var svcs struct{ Services []string }
	page := tracesPage{ID: iid}
	page.Err = jaegerGet("/api/v3/services", nil, &svcs)
	for _, s := range svcs.Services {
		if id, ok := strings.CutPrefix(s, "metabase-"); ok {
			page.IDs = append(page.IDs, id)
		}
	}
	sort.Strings(page.IDs)
	if page.ID == "" && len(page.IDs) > 0 {
		page.ID = page.IDs[0]
	}
	page.Jaeger = jaegerURL(page.ID)
	if page.Err == nil {
		now := time.Now()
		since := tracesSince(page.ID)
		var spans []span
		spans, page.Err = jaegerSpans(page.ID, since, now)
		page.traceIndex = traceFacets(spans)
		// Jaeger matches op and tag on the trace, not on one span, so together they find the operation's runs that used a database
		search := func(op, tag, value string) string {
			q := url.Values{"service": {"metabase-" + page.ID}, "limit": {"100"}, "lookback": {"custom"},
				"start": {fmt.Sprint(since.UnixMicro())}, "end": {fmt.Sprint(now.UnixMicro())}}
			if op != "" {
				q.Set("operation", op)
			}
			if tag != "" {
				q.Set("tags", string(must1(json.Marshal(map[string]string{tag: value}))))
			}
			return "https://jaeger." + uiHost() + "/search?" + q.Encode()
		}
		for i, f := range page.DBs {
			page.DBs[i].Link = search("", "db.name", f.Name)
			for j, op := range f.Items {
				f.Items[j].Link = search(op.Name, "db.name", f.Name)
			}
		}
		for _, f := range page.Tags {
			for j, v := range f.Items {
				f.Items[j].Link = search("", f.Name, v.Name)
			}
		}
		for _, group := range [][]facet{page.Requests, page.Jobs, page.Steps} {
			for _, f := range group {
				for j, op := range f.Items {
					f.Items[j].Link = search(op.Name, "", "")
				}
			}
		}
	}
	var b strings.Builder
	must(tracesTmpl.Execute(&b, page))
	webSend(w, 200, b.String(), "text/html; charset=utf-8")
}

func selftestTraces() {
	sql := map[string]string{"db.system": "x", "db.name": "wh", "db.statement": "SELECT 1", "thread.id": "1"}
	agent := "io.opentelemetry."
	idx := traceFacets([]span{
		{"t", "a", "", "DEFAULT.job", agent + "quartz-2.0", map[string]string{"thread.id": "1"}},
		{"t", "b", "a", "SELECT wh", agent + "jdbc", sql},
		{"t", "c", "a", "getConnection", agent + "jdbc", map[string]string{"db.system": "x", "db.name": "wh"}}, // no SQL
		{"u", "d", "gone", "sync", "app", map[string]string{"db.id": "2", "thread.id": "1", "code.line.number": "7"}},
		{"v", "e", "", "SELECT wh", agent + "jdbc", sql}, // no parent
		{"w", "f", "gone", "GET /api/card/1", agent + "jetty-12.0", nil},
		{"w", "g", "gone", "GET /api/card/1", "app", nil}, // the same request
		{"x", "h", "", "POST /api/card", "app", nil},
		{"y", "i", "", "GET /", "app", nil},
	})
	show := func(fs []facet) (out string) {
		for _, f := range fs {
			out += fmt.Sprintf("%s %d:", f.Name, f.N)
			for _, i := range f.Items {
				out += fmt.Sprintf(" %s %d,", i.Label(), i.N)
			}
			out += ";"
		}
		return
	}
	got := fmt.Sprint(show(idx.DBs), "|", show(idx.Tags), "|", show(idx.Requests), "|", show(idx.Jobs), "|", show(idx.Steps))
	if want := "wh 2: job 1,;|db.id 1: 2 1,;|/ 1: GET / 1,;/api/card 2: GET /api/card/1 1, POST /api/card 1,;| 1: job 1,;| 1: sync 1,;"; got != want {
		fail("traces: got  %s\nwant %s", got, want)
	}
	// a mistake in the template shows only when it runs
	must(tracesTmpl.Execute(io.Discard, tracesPage{IDs: []string{"1"}, traceIndex: idx}))
}

// --- code links ----------------------------------------------------------------

// sourceAt is the text of repoPath in metabase/metabase at a commit.
func sourceAt(hash, repoPath string) string {
	return string(httpGet("https://raw.githubusercontent.com/metabase/metabase/" + hash + "/" + repoPath))
}

// srcDefRE matches the `(def...` line of `name`.
//
// The name must end at whitespace, `)` or the end of the line. RE2 has no lookahead, but at the very end
// of a pattern consuming the delimiter matches the same lines.
func srcDefRE(name string) *regexp.Regexp {
	return regexp.MustCompile(`^\s*\((?:[\w.-]+/)?def\S*\s+(?:\^\S+\s+)*` + regexp.QuoteMeta(name) + `(?:[\s)]|$)`)
}

// githubSourceURL is the GitHub blob URL of a Clojure source path (`code.file.path` span attribute,
// e.g. metabase/sync/core.clj or metabase_enterprise/sso/api.clj) at the build hash in the instance's
// jar (version.properties). Without `line` (0), the line of the `def` of `fn` (`code.function.name`,
// e.g. metabase.search.impl/search, ns/name/fn--123, or ns.JobClass/fn--123 for a defjob) is found in
// the file read via sourceAt. Drivers that live under modules/drivers/ are not mapped; GitHub then
// shows a 404 for those few paths.
func githubSourceURL(iid, path string, line int, fn string) string {
	props := jarProps(instanceJar(iid))
	hash_ := props["hash"]
	if hash_ == "" {
		hash_ = "master"
	}
	repoPath := "src/" + path
	if strings.HasPrefix(path, "metabase_enterprise/") {
		repoPath = "enterprise/backend/src/" + path
	}
	if line == 0 && fn != "" {
		ns, rest, _ := strings.Cut(fn, "/")
		name := strings.Split(rest, "/")[0]
		if name == "" || strings.HasPrefix(name, "fn--") { // a defjob body: the job class is the last ns segment
			parts := strings.Split(ns, ".")
			name = parts[len(parts)-1]
		}
		name = strings.Split(name, "-primary-method-")[0] // defmethod bodies: find the multimethod
		// ponytail: no anchor is fine (GitHub does not answer, or has no such file)
		if err := catch(func() {
			re := srcDefRE(name)
			for n, text := range strings.Split(sourceAt(hash_, repoPath), "\n") {
				if re.MatchString(text) {
					line = n + 1
					break
				}
			}
		}); err != nil {
			logf("githubSourceURL: no line for %s in %s@%s: %s", fn, repoPath, hash_, err)
		}
	}
	url := fmt.Sprintf("https://github.com/metabase/metabase/blob/%s/%s", hash_, repoPath)
	if line > 0 {
		url += fmt.Sprintf("#L%d", line)
	}
	return url
}
