package main

// --- dev instances: a worktree of the Metabase repo, run from the uberjar it builds ----

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	devReleaseBranchRE = regexp.MustCompile(`^release-x\.(\d+)\.x`)
	devBetaTagRE       = regexp.MustCompile(`v0\.(\d+)\.0-beta`)
	devSlugRE          = regexp.MustCompile(`[^a-z0-9-]`)
	devDashRE          = regexp.MustCompile(`-+`)
	devWorktreePrefix  = regexp.MustCompile(`^worktree-`)
	srcV1RE            = regexp.MustCompile(`^v1\.`)
)

func worktreeOf(iid string) string {
	return filepath.FromSlash(strings.TrimSpace(readFile(filepath.Join(instanceDir(iid), "worktree"))))
}

func devJar(iid string) string {
	return filepath.Join(worktreeOf(iid), "target/uberjar/metabase.jar")
}

func gitOut(wt string, args ...string) string {
	// rstrip only: `status --porcelain` lines start with a space when the index is clean, and strip() would eat it
	return strings.TrimRight(run(append([]string{"git", "-C", wt}, args...)...), "\n")
}

// devChanges returns the paths changed in the worktree after `since` (the zero Time = everything):
// files git sees as modified or untracked whose mtime is newer, plus the files of the commits made
// since. Build output and node_modules are gitignored, so they never count. `porcelain` is the output
// of `git status --porcelain --untracked-files=all`, passed in because it costs ~0.3 s on the Metabase
// worktree and devStatus needs the same lines twice.
func devChanges(wt, porcelain string, since time.Time) []string {
	out := map[string]bool{}
	for _, line := range strings.Split(porcelain, "\n") {
		if len(line) < 3 {
			continue
		}
		parts := strings.Split(line[3:], " -> ")
		path := parts[len(parts)-1]
		st, err := os.Stat(filepath.Join(wt, path))
		if err != nil {
			out[path] = true // deleted: counts as a change
		} else if since.IsZero() || st.ModTime().After(since) {
			out[path] = true
		}
	}
	if !since.IsZero() {
		for _, p := range strings.Fields(gitOut(wt, "log", "--since="+strconv.FormatInt(since.Unix(), 10), "--name-only", "--format=")) {
			out[p] = true
		}
	}
	paths := make([]string, 0, len(out))
	for p := range out {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// DevStatus is a dev instance's worktree against its jar.
type DevStatus struct {
	Branch, Hash string
	Dirty        int      // files git sees as changed
	Gone         bool     // the worktree no longer exists
	Stale        bool     // the jar is missing or older than the code
	Reason       string   // why it is stale
	Changed      []string `json:",omitempty"` // files newer than the jar
}

func devStatus(iid string) DevStatus {
	wt := worktreeOf(iid)
	jar := devJar(iid)
	if !exists(wt) {
		// The worktree was deleted or pruned from under us -- Claude's .claude/worktrees do that
		// routinely. The instance record is still here and `mbp rm <id>` still has to work, so
		// report it instead of letting every git call fail.
		return DevStatus{Branch: "?", Hash: "?", Gone: true, Stale: true, Reason: "worktree is gone"}
	}
	porcelain := gitOut(wt, "status", "--porcelain", "--untracked-files=all")
	st := DevStatus{
		Branch: gitOut(wt, "rev-parse", "--abbrev-ref", "HEAD"),
		Hash:   gitOut(wt, "rev-parse", "--short=7", "HEAD"),
		Dirty:  len(devChanges(wt, porcelain, time.Time{})),
	}
	if !exists(jar) {
		st.Stale, st.Reason = true, "no jar yet"
	} else {
		st.Changed = devChanges(wt, porcelain, mtime(jar))
		if len(st.Changed) > 0 {
			st.Stale, st.Reason = true, fmt.Sprintf("%d files newer than the jar", len(st.Changed))
		}
	}
	return st
}

// devLabel is what `ls` and the dashboard show in the version column: `<branch> @ <hash> +<dirty> (stale)`.
func devLabel(iid string) string {
	st := devStatus(iid)
	if st.Gone {
		return "worktree gone: " + worktreeOf(iid)
	}
	s := fmt.Sprintf("%s @ %s", st.Branch, st.Hash)
	if st.Dirty > 0 {
		s += fmt.Sprintf(" +%d", st.Dirty)
	}
	if st.Stale {
		s += " (stale)"
	}
	return s
}

// devVersion is the version a dev jar is labelled with. A local build cannot use `git describe` like
// the build script does: since 0.60 the beta tags are cut on the release branches, so master has no
// reachable tag newer than v0.60.0-beta and would call itself v1.60.1-SNAPSHOT. CI passes the version
// explicitly; so does this: the major of a `release-x.NN.x` branch, else the newest `v0.NN.0-beta` tag
// plus one (master is always one past the last cut).
func devVersion(wt string) string {
	branch := gitOut(wt, "rev-parse", "--abbrev-ref", "HEAD")
	if m := devReleaseBranchRE.FindStringSubmatch(branch); m != nil {
		return fmt.Sprintf("v1.%s.0-SNAPSHOT", m[1])
	}
	best := 0
	for _, m := range devBetaTagRE.FindAllStringSubmatch(gitOut(wt, "tag", "-l", "v0.*.0-beta"), -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > best {
			best = n
		}
	}
	if best == 0 {
		return "v1.0.0-SNAPSHOT"
	}
	return fmt.Sprintf("v1.%d.0-SNAPSHOT", best+1)
}

// devBuild builds the worktree's EE uberjar when it is missing or older than the code (always with
// `force`). A change under frontend/ (or no jar) runs the full build, else only the backend steps,
// which reuse the frontend already in the jar's resources. Output goes to instances/<id>/build.log.
func devBuild(iid string, force bool) {
	wt, jar := worktreeOf(iid), devJar(iid)
	st := devStatus(iid)
	if !(force || st.Stale) {
		return
	}
	full := !exists(jar)
	for _, p := range st.Changed {
		if strings.HasPrefix(p, "frontend/") || strings.HasPrefix(p, "enterprise/frontend/") {
			full = true
		}
	}
	spec := fmt.Sprintf(`{:edition :ee :version "%s"`, devVersion(wt))
	if full {
		spec += "}"
	} else {
		spec += " :steps [:version :uberjar]}"
	}
	logfile := filepath.Join(instanceDir(iid), "build.log")
	kind := "backend only"
	if full {
		kind = "full build, a while"
	}
	logf("Building %s from %s (%s; %s) -> %s", iid, wt, st.Reason, kind, logfile)
	t := time.Now()
	f := must1(os.Create(logfile))
	cmd := exec.Command("./bin/build.sh", spec)
	cmd.Dir = wt
	cmd.Stdout, cmd.Stderr = f, f
	cmd.Env = envWith(map[string]string{"MB_EDITION": "ee", "INTERACTIVE": "false"})
	cmd.SysProcAttr = detachAttr() // a process group of its own, so stopInstance can end the build with its children
	err := cmd.Start()
	if err == nil {
		writeFile(buildPidfile(iid), strconv.Itoa(cmd.Process.Pid))
		err = cmd.Wait()
		os.Remove(buildPidfile(iid))
	}
	f.Close()
	if err != nil || !exists(jar) {
		lines := strings.Split(strings.TrimRight(readFile(logfile), "\n"), "\n")
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		code := -1 // the build never started (no ./bin/build.sh): no exit status to report
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		fail("build of %s failed (exit %d); last lines of %s:\n%s",
			iid, code, logfile, strings.Join(lines, "\n"))
	}
	// the jar is newer than everything it was built from, however long the build took
	// (this also drops it from the jarProps cache, which is keyed on the mtime)
	now := time.Now()
	must(os.Chtimes(jar, now, now))
	logf("Built %s in %ds", iid, int(time.Since(t).Seconds()))
}

// buildPidfile holds the pid of a running devBuild: stopInstance ends it, so a stop or rm during a build does not
// let the start that waits for it go on.
func buildPidfile(iid string) string { return filepath.Join(instanceDir(iid), "build.pid") }

// devName is the instance id for a worktree: the branch without Claude's `worktree-` prefix, as a
// hostname label.
func devName(wt, name string) string {
	if name == "" {
		name = devWorktreePrefix.ReplaceAllString(gitOut(wt, "rev-parse", "--abbrev-ref", "HEAD"), "")
	}
	name = strings.Trim(devDashRE.ReplaceAllString(devSlugRE.ReplaceAllString(strings.ToLower(name), "-"), "-"), "-")
	if !DEV_ID_RE.MatchString(name) || ID_RE.MatchString(name) || COMMANDS[name] {
		fail("%q cannot be an instance id (a hostname label that is not a number or an mbp command); pick one with --as <name>", name)
	}
	return name
}

// devCreate registers `path`, a checkout of the Metabase repo, as dev instance `name`
// (default: from its branch).

// devCreateID is devCreate returning the new id (`mbp dev <path>` starts the instance it just created).
func devCreateID(path, name string) string {
	wt := devRealpath(path)
	var top string
	if err := catch(func() { top = filepath.FromSlash(gitOut(wt, "rev-parse", "--show-toplevel")) }); err != nil {
		fail("%s is not a git checkout", path)
	}
	if !exists(filepath.Join(top, "bin/build.sh")) {
		fail("%s is not a Metabase checkout (no bin/build.sh)", top)
	}
	iid := devName(top, name)
	if fi, err := os.Stat(instanceDir(iid)); err == nil && fi.IsDir() && !isDev(iid) {
		fail("an instance %s already exists and is not a dev instance", iid)
	}
	mkdirAll(filepath.Join(instanceDir(iid), "plugins"))
	writeFile(filepath.Join(instanceDir(iid), "worktree"), top+"\n")
	logf("%s -> %s (%s)", iid, top, instanceURL(iid))
	return iid
}

// devRealpath is os.path.realpath(os.path.expanduser(path)).
func devRealpath(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(h, path[1:])
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if p, err := filepath.EvalSymlinks(abs); err == nil {
		return p
	}
	return abs
}

// SRC_MIRROR is a blob-less depth-1 bare clone of metabase/metabase for Jaeger's code links (~2 MB/release)
var SRC_MIRROR = filepath.Join(HOME, "git/metabase-src.git")

const SRC_REPO = "https://github.com/metabase/metabase.git"

// sourceAt is the text of `repoPath` at a release tag, from SRC_MIRROR: a bare clone with no blobs and
// no history that fetches each release tag (~1 s, trees only) and each file (~0.5 s) once and serves
// them from disk after that. The jar's tag is v1.x (EE); git's is v0.x.
func sourceAt(tag, repoPath string) string {
	git := func(args ...string) (string, int) {
		cmd := exec.Command("git", append([]string{"-C", SRC_MIRROR}, args...)...)
		out, _ := cmd.Output()
		return string(out), cmd.ProcessState.ExitCode()
	}
	if fi, err := os.Stat(SRC_MIRROR); err != nil || !fi.IsDir() {
		logf("Downloading %s -> %s (for Jaeger's code links)", SRC_REPO, SRC_MIRROR)
		run("git", "clone", "--bare", "--quiet", "--filter=blob:none", "--depth", "1",
			SRC_REPO, SRC_MIRROR)
	}
	gtag := srcV1RE.ReplaceAllString(tag, "v0.")
	if _, code := git("cat-file", "-e", gtag+"^{commit}"); code != 0 {
		logf("Downloading %s @ %s -> %s", SRC_REPO, gtag, SRC_MIRROR)
		git("fetch", "--quiet", "--depth", "1", "origin", "refs/tags/"+gtag+":refs/tags/"+gtag)
	}
	out, _ := git("cat-file", "-p", gtag+":"+repoPath)
	return out
}

// devDefRE matches the `(def...` line of `name`.
//
// The name must end at whitespace, `)` or the end of the line. RE2 has no lookahead, but at the very end
// of a pattern consuming the delimiter matches the same lines.
func devDefRE(name string) *regexp.Regexp {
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
	hash_, tag := props["hash"], props["tag"]
	if hash_ == "" {
		hash_ = "master"
	}
	if tag == "" {
		tag = "master"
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
		// ponytail: no anchor is fine (no git, no network for the first fetch, a local build)
		if err := catch(func() {
			re := devDefRE(name)
			for n, text := range strings.Split(sourceAt(tag, repoPath), "\n") {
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
