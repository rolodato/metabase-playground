package main

// pr.go — the jars that Metabase's CI builds for pull requests. Their version is v1.67.0-654de9f63333g: the major that the
// PR is for, and the commit. That names the CI artifact, so a missing jar can be downloaded again like a release's.

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	prURLRE         = regexp.MustCompile(`^https://github\.com/metabase/metabase/pull/(\d+)(?:[/?#].*)?$`)
	releaseBranchRE = regexp.MustCompile(`^(?:refs/heads/)?release-x\.(\d+)\.x$`)
	// The g (git) keeps versionKey from taking a commit with only decimal digits for a version number.
	commitBuildRE = regexp.MustCompile(`^v[01]\.\d+\.0-([0-9a-f]{12})g$`)
)

var githubAPI = "https://api.github.com/repos/metabase/metabase/" // a variable for the selftest

// githubToken is GH_TOKEN, else GITHUB_TOKEN (gh's own order), else what git would log in to github.com with, else "".
func githubToken() string {
	return or(os.Getenv("GH_TOKEN"), or(os.Getenv("GITHUB_TOKEN"), gitCredential()))
}

// gitCredential asks git's credential helpers (the Keychain, Git Credential Manager, gh...) once, and never the user.
// "" also when there is no git: mbp does not need it. A variable for the selftest.
var gitCredential = sync.OnceValue(func() string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "git", "-c", "credential.interactive=false", "credential", "fill")
	c.Dir = HOME // not the config of a repo we happen to be in
	c.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	// an empty GIT_ASKPASS turns off core.askPass and SSH_ASKPASS too
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GCM_INTERACTIVE=never")
	out, err := c.Output()
	if err != nil {
		return ""
	}
	return credentialPassword(string(out))
})

// credentialPassword is the password in the key=value lines that git prints; GitHub's is a token.
func credentialPassword(out string) string {
	for line := range strings.Lines(out) {
		if p, ok := strings.CutPrefix(line, "password="); ok {
			return strings.TrimRight(p, "\r\n")
		}
	}
	return ""
}

func githubHeaders() map[string]string {
	if tok := githubToken(); tok != "" {
		return map[string]string{"Authorization": "Bearer " + tok}
	}
	return nil // enough for everything but the download, with a lower rate limit
}

func githubJSON(path string, v any) {
	must(json.Unmarshal(httpReq("GET", githubAPI+path, nil, githubHeaders(), 30*time.Second), v))
}

// resolvePR gives the instance name and the version for the URL of a pull request, at its newest commit.
func resolvePR(prURL, edition string) (iid, version string) {
	m := prURLRE.FindStringSubmatch(prURL)
	if m == nil {
		fail("not a Metabase pull request: %s (expected like https://github.com/metabase/metabase/pull/12345)", prURL)
	}
	var pr struct {
		Title string
		Head  struct{ SHA string }
		Base  struct{ Ref string }
	}
	githubJSON("pulls/"+m[1], &pr)
	var refs []struct{ Ref string }
	if !releaseBranchRE.MatchString(pr.Base.Ref) {
		githubJSON("git/matching-refs/heads/release-x.", &refs)
	}
	names := make([]string, len(refs))
	for i, r := range refs {
		names[i] = r.Ref
	}
	iid = "pr-" + m[1]
	if edition == "oss" {
		iid += "-oss" // so that both builds of a PR can run
	}
	version = fmt.Sprintf("%s%d.0-%.12sg", inEdition("", edition), prMajor(pr.Base.Ref, names), pr.Head.SHA)
	logf("PR #%s %q is %s", m[1], pr.Title, version) // %q: the title is anyone's text, and this is a terminal
	return iid, version
}

// prMajor is the major that a PR into `base` is for: the release branch's, else the one after the newest release branch.
// ponytail: a PR stacked on a backport counts as master's; follow the stack if that matters.
func prMajor(base string, releaseBranches []string) int {
	if m := releaseBranchRE.FindStringSubmatch(base); m != nil {
		return atoi0(m[1])
	}
	newest := 0
	for _, b := range releaseBranches {
		if m := releaseBranchRE.FindStringSubmatch(b); m != nil {
			newest = max(newest, atoi0(m[1]))
		}
	}
	if newest == 0 {
		fail("GitHub lists no release branches of Metabase")
	}
	return newest + 1
}

// commitBuildURL is where the CI artifact (a zip with the jar) of a commit build is.
func commitBuildURL(version string) string {
	if githubToken() == "" {
		fail("GitHub needs a login to download a CI build, and git has none for https://github.com. With the GitHub CLI: " +
			"gh auth login, then gh auth setup-git. Or create a token at https://github.com/settings/tokens (classic, " +
			"scope `repo`) and set GH_TOKEN")
	}
	var commit struct{ SHA string }
	githubJSON("commits/"+commitBuildRE.FindStringSubmatch(version)[1], &commit)
	type repoRun struct {
		HeadSHA string `json:"head_sha"`
		Repo    int    `json:"repository_id"`
		Head    int    `json:"head_repository_id"`
	}
	var found struct {
		Artifacts []struct {
			ID      int
			Expired bool
			Run     repoRun `json:"workflow_run"`
		}
	}
	name := fmt.Sprintf("metabase-%s-%s-uberjar", editionOf(version), commit.SHA)
	githubJSON("actions/artifacts?name="+name, &found)
	for _, a := range found.Artifacts {
		// A PR from a fork can upload an artifact under any name, so also under that of another PR's commit.
		if !a.Expired && (a.Run.HeadSHA == commit.SHA || a.Run.Head == a.Run.Repo) {
			return githubAPI + "actions/artifacts/" + strconv.Itoa(a.ID) + "/zip"
		}
	}
	fail("CI has no %s jar for commit %.7s: it is still building, failed, was skipped, or expired; see "+
		"https://github.com/metabase/metabase/commit/%s", editionOf(version), commit.SHA, commit.SHA)
	return ""
}

// unzipJar replaces the CI artifact at path with the metabase.jar inside it.
func unzipJar(path string) {
	tmp := path + ".unzip"
	defer os.Remove(tmp) // gone after the rename
	func() {
		z := must1(zip.OpenReader(path))
		defer z.Close()
		for _, f := range z.File {
			if filepath.Base(f.Name) != "metabase.jar" {
				continue
			}
			r := must1(f.Open())
			defer r.Close()
			w := must1(os.Create(tmp))
			defer w.Close()
			must1(io.Copy(w, r)) // checks the CRC
			must(w.Close())
			return
		}
		fail("the CI artifact has no metabase.jar")
	}()
	must(os.Rename(tmp, path))
}

// selftestPR runs a PR's URL through to its jar, against a fake GitHub.
func selftestPR() {
	const sha, version = "654de9f63333aff5a83466da8197d6950c6bc67a", "v1.67.0-654de9f63333g"
	home, api, git, gh, tok := HOME, githubAPI, gitCredential, os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN")
	HOME = must1(os.MkdirTemp("", "mbp-pr"))
	defer func() {
		os.RemoveAll(HOME)
		HOME, githubAPI, gitCredential = home, api, git
		os.Setenv("GH_TOKEN", gh)
		os.Setenv("GITHUB_TOKEN", tok)
	}()
	os.Setenv("GH_TOKEN", "")
	os.Setenv("GITHUB_TOKEN", "")
	gitCredential = func() string { return "" }
	artifacts := ""
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z := zip.NewWriter(w)
		must1(must1(z.Create("COMMIT-ID")).Write([]byte("654de9f")))
		must1(must1(z.Create("target/uberjar/metabase.jar")).Write([]byte("the jar")))
		must(z.Close())
	}))
	defer storage.Close()
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pulls/91175":
			fmt.Fprintf(w, `{"title": "x", "head": {"sha": %q}, "base": {"ref": "master"}}`, sha)
		case "/git/matching-refs/heads/release-x.":
			io.WriteString(w, `[{"ref": "refs/heads/release-x.9.x"}, {"ref": "refs/heads/release-x.66.x"}, {"ref": "refs/heads/release-x.70.x-old"}]`)
		case "/commits/654de9f63333":
			fmt.Fprintf(w, `{"sha": %q}`, sha)
		case "/actions/artifacts":
			if r.URL.Query().Get("name") == "metabase-ee-"+sha+"-uberjar" {
				fmt.Fprintf(w, `{"artifacts": [%s]}`, artifacts)
			}
		case "/actions/artifacts/3/zip":
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(401)
				return
			}
			http.Redirect(w, r, storage.URL, 302)
		default:
			w.WriteHeader(404)
		}
	}))
	defer github.Close()
	githubAPI = github.URL + "/"

	for _, u := range []string{"https://github.com/metabase/metabase/pull/91175", "https://github.com/metabase/metabase/pull/91175/files?w=1#x"} {
		if n, v := resolvePR(u, "ee"); n != "pr-91175" || v != version || !validName(n) {
			fail("resolve_pr(%s) = %s, %s", u, n, v)
		}
	}
	for _, u := range []string{"https://github.com/metabase/metabase/issues/91175", "https://github.com/x/metabase/pull/91175", "https://github.com/metabase/metabase/pull/91175x"} {
		if catch(func() { resolvePR(u, "ee") }) == nil {
			fail("resolve_pr took %s", u)
		}
	}
	if n, v := resolvePR("https://github.com/metabase/metabase/pull/91175", "oss"); n != "pr-91175-oss" || v != "v0.67.0-654de9f63333g" || !validName(n) {
		fail("resolve_pr for OSS = %s, %s", n, v)
	}
	if got := prMajor("release-x.64.x", nil); got != 64 {
		fail("pr_major of a backport = %d", got)
	}
	if a, b := versionKey("v1.67.0-123456789012g"), versionKey(version); slices.Compare(a, b) != 0 {
		fail("one commit is a newer version than another: %v, %v", a, b) // upgrade would run migrate down
	}

	if err := catch(func() { downloadJar(version) }); err == nil || !strings.Contains(err.Error(), "GH_TOKEN") {
		fail("a CI build without a token: %v", err)
	}
	gitCredential = func() string { return credentialPassword("protocol=https\nusername=password=x\npassword=a=b\n") }
	if got := githubToken(); got != "a=b" {
		fail("the token from git is %q", got)
	}
	os.Setenv("GITHUB_TOKEN", "second")
	if got := githubToken(); got != "second" {
		fail("GITHUB_TOKEN gives %q", got)
	}
	os.Setenv("GH_TOKEN", "tok") // wins, and the fake GitHub takes no other
	for _, kv := range childEnv(serveEnv()) {
		if strings.HasPrefix(kv, "GH_TOKEN=") || strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			fail("a child process gets the GitHub token")
		}
	}
	expired := `{"id": 1, "expired": true, "workflow_run": {"head_sha": "` + sha + `"}}`
	forged := `{"id": 2, "workflow_run": {"head_sha": "other", "repository_id": 1, "head_repository_id": 2}}`
	artifacts = expired + "," + forged
	if err := catch(func() { downloadJar(version) }); err == nil || !strings.Contains(err.Error(), "CI has no ee jar") {
		fail("took an expired or a forged CI build: %v", err)
	}
	artifacts += `, {"id": 3, "workflow_run": {"head_sha": "` + sha + `", "repository_id": 1, "head_repository_id": 2}}`
	downloadJar(version)
	if got := readFile(filepath.Join(HOME, "jars/"+version+".jar")); got != "the jar" {
		fail("the jar of a CI build is %q", got)
	}
	if n := len(must1(os.ReadDir(filepath.Join(HOME, "jars")))); n != 1 {
		fail("a CI build left %d files", n)
	}
}
