package main

// jars.go — serialization export/import and the jar cache.

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- serialization export / import ----------------------------------------------

func doExport(iid, path string) string {
	app := instancePort(iid)
	base := fmt.Sprintf("http://localhost:%d", app)
	if path == "" {
		path = fmt.Sprintf("mbexport-%s-%s", iid, time.Now().Format("2006-01-02T150405"))
	}
	logf("Exporting serialization from metabase-%s to %s", iid, path)
	data := httpReq("POST", base+"/api/ee/serialization/export?continue_on_error=true", []byte{},
		map[string]string{"X-Api-Key": secret("api-key"), "X-Forwarded-Proto": "https"}, 600*time.Second)
	tgz := path + ".tgz"
	must(os.WriteFile(tgz, data, 0o644))
	mkdirAll(path)
	untarInto(tgz, path)
	must(os.Remove(tgz))
	logf("Export saved to %s", path)
	return path
}

// untarInto unpacks tgz into dest, dropping the first path component of every member
// (the export's own top-level dir).
func untarInto(tgz, dest string) {
	f := must1(os.Open(tgz))
	defer f.Close()
	gz := must1(gzip.NewReader(f))
	defer gz.Close()
	t := tar.NewReader(gz)
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		must(err)
		_, rest, ok := strings.Cut(h.Name, "/")
		if !ok || rest == "" {
			continue
		}
		// tarfile(filter="data"): no absolute paths, no escaping the destination
		out := filepath.Join(dest, filepath.Clean("/"+rest))
		switch h.Typeflag {
		case tar.TypeDir:
			mkdirAll(out)
		case tar.TypeReg:
			mkdirAll(filepath.Dir(out))
			w := must1(os.Create(out))
			_, err := io.Copy(w, t)
			w.Close()
			must(err)
		}
	}
}

func doImport(iid, path string) {
	if path == "" {
		path = "."
	}
	app := instancePort(iid)
	base := fmt.Sprintf("http://localhost:%d", app)
	logf("Importing serialization from %s into metabase-%s", path, iid)
	tgz := filepath.Join(HOME, "import-"+jarUUID()+".tgz")
	tarGzDir(path, tgz)
	boundary := jarUUID()
	body := []byte(fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"import.tgz\"\r\n"+
		"Content-Type: application/gzip\r\n\r\n", boundary))
	body = append(body, must1(os.ReadFile(tgz))...)
	body = append(body, []byte(fmt.Sprintf("\r\n--%s--\r\n", boundary))...)
	must(os.Remove(tgz))
	out := httpReq("POST", base+"/api/ee/serialization/import", body,
		map[string]string{"X-Api-Key": secret("api-key"), "X-Forwarded-Proto": "https", "Content-Type": "multipart/form-data; boundary=" + boundary},
		600*time.Second)
	os.Stdout.Write(out)
	logf("Import complete")
}

func jarUUID() string {
	var b [16]byte
	must1(rand.Read(b[:]))
	return hex.EncodeToString(b[:])
}

// tarGzDir writes dir into tgz, with dir itself as "." (tarfile.add(path, arcname=".")).
func tarGzDir(dir, tgz string) {
	f := must1(os.Create(tgz))
	defer f.Close()
	gz := gzip.NewWriter(f)
	t := tar.NewWriter(gz)
	must(filepath.Walk(dir, func(p string, st os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := "."
		if rel != "." {
			name = "./" + filepath.ToSlash(rel)
		}
		h, err := tar.FileInfoHeader(st, "")
		if err != nil {
			return err
		}
		h.Name = name
		if st.IsDir() {
			h.Name += "/"
		}
		if err := t.WriteHeader(h); err != nil || !st.Mode().IsRegular() {
			return err
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(t, src)
		return err
	}))
	must(t.Close())
	must(gz.Close())
}

// --- jars ------------------------------------------------------------------------

// jarURL is where a release's jar is, "" for a commit build: that takes a lookup (commitBuildURL).
func jarURL(version string) string {
	if commitBuildRE.MatchString(version) {
		return ""
	}
	if editionOf(version) == "ee" {
		return "https://downloads.metabase.com/enterprise/" + version + "/metabase.jar"
	}
	return "https://downloads.metabase.com/" + version + "/metabase.jar"
}

// dockerImage is the published image of a version, e.g. metabase/metabase-enterprise:v1.66.1; "" for a commit build.
func dockerImage(version string) string {
	if commitBuildRE.MatchString(version) {
		return ""
	}
	return DOCKER_REPOS[editionOf(version)] + ":" + version
}

// remoteVersions returns all published versions, newest first. edition "" means both (ee + oss).
// The source is the Docker registry's tag list: every release, beta and patch build back to v0.12 in one
// call per edition (version-info*.json only goes back to 52 and was checked to add nothing on 2026-12-17).
func remoteVersions(edition string) []string {
	var out []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for ed, repo := range DOCKER_REPOS {
		if edition != "" && ed != edition {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var auth struct{ Token string }
			var tags struct{ Tags []string }
			if catch(func() {
				httpJSON("https://auth.docker.io/token?service=registry.docker.io&scope=repository:"+repo+":pull", &auth)
				must(json.Unmarshal(httpReq("GET", "https://registry-1.docker.io/v2/"+repo+"/tags/list?n=10000", nil,
					map[string]string{"Authorization": "Bearer " + auth.Token}, 0), &tags))
			}) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, t := range tags.Tags {
				if TAG_RE.MatchString(t) {
					out = append(out, t)
				}
			}
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	uniq := out[:0]
	for _, v := range out {
		if v != "" && !seen[v] {
			seen[v] = true
			uniq = append(uniq, v)
		}
	}
	sort.Slice(uniq, func(i, j int) bool {
		return slices.Compare(versionKey(uniq[i]), versionKey(uniq[j])) > 0
	})
	return uniq
}

var versionAliasRE = regexp.MustCompile(`^(latest|lts)(-oss)?$`)

// expandAlias turns latest into the prefix of every release (v1) and lts into that of the LTS major (v1.64); with
// -oss, v0 and v0.64. Anything else stays as it is.
func expandAlias(what string, lts func() int) string {
	m := versionAliasRE.FindStringSubmatch(what)
	if m == nil {
		return what
	}
	edition := map[string]string{"": "v1", "-oss": "v0"}[m[2]]
	if m[1] == "latest" {
		return edition
	}
	return fmt.Sprintf("%s.%d", edition, lts())
}

type majorSupport struct {
	Major    int
	Released string // YYYY-MM-DD
	LTS      bool
}

// newestLTS is the newest LTS major released by today (YYYY-MM-DD), 0 when there is none.
func newestLTS(ms []majorSupport, today string) int {
	n := 0
	for _, m := range ms {
		if m.LTS && m.Released <= today {
			n = max(n, m.Major)
		}
	}
	return n
}

// ltsMajor asks the file that Metabase's own update check reads; both editions have the same majors.
func ltsMajor() int {
	var info struct {
		Support []majorSupport `json:"major_version_support"`
	}
	httpJSON("https://static.metabase.com/version-info-ee.json", &info)
	n := newestLTS(info.Support, time.Now().UTC().Format(time.DateOnly))
	if n == 0 {
		fail("version-info-ee.json names no LTS version")
	}
	return n
}

// resolveVersion turns 66, 66.2, v0.66 or an alias (latest, lts-oss) into the newest matching release (EE unless it says
// v0 or -oss). A prerelease counts only for a prefix that has no release yet. An exact version (v1.66.2)
// stays as it is. The downloaded jars count too, so it works offline.
func resolveVersion(what string) string {
	if instVersionRE.MatchString(what) {
		return what
	}
	if what == "" { // `mbp start "$unset"`
		fail("the version is empty (expected like latest, lts, 66, 66.2 or v1.66.2)")
	}
	logf("Looking up Metabase %s", what)
	what = expandAlias(what, ltsMajor)
	edition := "ee"
	if strings.HasPrefix(what, "v0") {
		edition = "oss"
	}
	vs := remoteVersions(edition)
	for _, j := range jars() {
		if j.Ready && j.Edition == edition && !commitBuildRE.MatchString(j.Version) { // 67 is never a PR's build
			vs = append(vs, j.Version)
		}
	}
	if v := newestMatch(vs, what); v != "" {
		return v
	}
	fail("no %s version matches %q (expected like latest, lts, 66, 66.2 or v1.66.2; see: mbp versions -a)", edition, what)
	return ""
}

// inEdition makes a version prefix without an edition (66) one of the given edition (v0.66). An alias names its own:
// latest and lts are always EE.
func inEdition(what, edition string) string {
	if strings.HasPrefix(what, "v") || versionAliasRE.MatchString(what) {
		return what
	}
	return map[string]string{"oss": "v0.", "ee": "v1."}[edition] + what
}

// withEdition applies --oss or --ee ("" for neither) to a version, and refuses one of the other edition.
func withEdition(what, edition string) string {
	oss := strings.HasPrefix(what, "v0") || strings.HasSuffix(what, "-oss")
	switch {
	case edition == "":
		return what
	case edition == "oss" && !oss && versionAliasRE.MatchString(what):
		return what + "-oss"
	case edition == "oss" && strings.HasPrefix(what, "v1"), edition == "ee" && oss:
		fail("%s is not a version of Metabase %s, so it does not go with --%s", what, strings.ToUpper(edition), edition)
	}
	return inEdition(what, edition)
}

func newestMatch(vs []string, prefix string) string {
	vs = slices.DeleteFunc(slices.Clone(vs), func(v string) bool { return !matchesVersion(v, prefix) })
	slices.SortFunc(vs, func(a, b string) int { return slices.Compare(versionKey(b), versionKey(a)) })
	for _, v := range vs {
		if !strings.Contains(v, "-") {
			return v
		}
	}
	if prefix == "" || len(vs) == 0 {
		return ""
	}
	return vs[0]
}

// JAR_TOTAL: version -> Content-Length in MB of a download running in this process
// (the dashboard shows x / y MB). Written by the download goroutine, read by the UI's
// request goroutines through jars(), so it needs a lock.
var (
	jarTotalMu sync.Mutex
	JAR_TOTAL  = map[string]int{}
)

func jarTotalSet(version string, mb int) {
	jarTotalMu.Lock()
	JAR_TOTAL[version] = mb
	jarTotalMu.Unlock()
}

func jarTotalGet(version string) int {
	jarTotalMu.Lock()
	defer jarTotalMu.Unlock()
	return JAR_TOTAL[version]
}

// jarDownloading returns the .part path of an in-progress download of version, or ""
// ("" = not downloading).
func jarDownloading(version string) string {
	part := filepath.Join(HOME, "jars/"+version+".jar.part")
	if exists(part) {
		return part
	}
	return ""
}

// downloadJar: what = a version like v1.65.8 (edition implied) or a major like 65
// (latest patch of `edition`). Returns the version it downloaded (or already had).
func downloadJar(what string) string {
	version := resolveVersion(what)
	mkdirAll(filepath.Join(HOME, "jars"))
	dest := filepath.Join(HOME, "jars/"+version+".jar")
	if exists(dest) {
		logf("%s already downloaded", version)
		return version
	}
	// the .part file is both the scratch file and the "a download is running" marker
	// (jar_downloading / the dashboard's ↓ progress); it is removed on failure, so a
	// crashed download does not wedge the version forever.
	tmp := dest + ".part"
	if exists(tmp) {
		fail("%s is already downloading", version)
	}
	url, headers := jarURL(version), map[string]string(nil)
	if url == "" {
		url, headers = commitBuildURL(version), githubHeaders()
	}
	logf("Downloading %s -> %s", url, dest)
	err := catch(func() {
		// not Client.Timeout: that is a deadline for the whole body, and a 700 MB jar
		// takes longer than any of it. urlopen(timeout=60) is per-socket-operation.
		client := &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 60 * time.Second}).DialContext,
			ResponseHeaderTimeout: 60 * time.Second,
		}}
		req := must1(http.NewRequest("GET", url, nil))
		for k, v := range headers {
			req.Header.Set(k, v) // not sent on to the storage host that GitHub redirects to
		}
		resp := must1(client.Do(req))
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			fail("HTTP %d", resp.StatusCode)
		}
		f := must1(os.Create(tmp))
		defer f.Close()
		n, _ := strconv.Atoi(resp.Header.Get("Content-Length"))
		jarTotalSet(version, n>>20)
		buf := make([]byte, 1<<20)
		must1(io.CopyBuffer(f, resp.Body, buf))
		must(f.Close())
		if headers != nil {
			unzipJar(tmp)
		}
	})
	if err != nil {
		if exists(tmp) {
			os.Remove(tmp)
		}
		fail("download failed: %s (%s)", url, err)
	}
	must(os.Rename(tmp, dest))
	logf("Saved %s.jar", version)
	return version
}

var (
	jarNameRE = regexp.MustCompile(`^(v[01](?:\.\d+){2,}(?:-[\w.]+)?)\.jar(\.part)?$`)
)

// Jar is a downloaded (or downloading) jars/<version>.jar.
type Jar struct {
	Version, Edition string
	Major            int
	Ready            bool // false while it downloads (jars/<version>.jar.part)
	SizeMB           int
	TotalMB          int `json:",omitempty"` // only while it downloads, when the server sent a length
}

// jars lists the downloaded jars, jars/<version>.jar, newest first.
func jars() []Jar {
	d := filepath.Join(HOME, "jars")
	ents, err := os.ReadDir(d)
	if err != nil {
		return nil
	}
	out := []Jar{}
	for _, e := range ents {
		m := jarNameRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		part := m[2] != ""
		total := 0
		if part {
			total = jarTotalGet(m[1])
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Jar{m[1], editionOf(m[1]), majorOf(m[1]), !part, int(st.Size() >> 20), total})
	}
	sort.Slice(out, func(i, j int) bool {
		return slices.Compare(versionKey(out[i].Version), versionKey(out[j].Version)) > 0
	})
	return out
}
