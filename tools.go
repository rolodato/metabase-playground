package main

// --- runtimes (java, caddy, mailpit, pg, jaeger, otel) ---------------------------

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var javaVersionRE = regexp.MustCompile(`version "(\d+)`)

func toolURL(name string) string {
	v := TOOL_VERSIONS[name]
	ext := "tar.gz"
	if OS == "windows" {
		ext = "zip"
	}
	// several projects ship their mac builds as "darwin"
	osName := OS
	if OS == "mac" {
		osName = "darwin"
	}
	switch name {
	case "caddy":
		return "https://github.com/caddyserver/caddy/releases/download/v" + v + "/caddy_" + v + "_" + OS + "_" + ARCH + "." + ext
	case "mailpit":
		return "https://github.com/axllent/mailpit/releases/download/v" + v + "/mailpit-" + osName + "-" + ARCH + "." + ext
	case "jaeger": // Jaeger v2 all-in-one: collector + Badger store + UI in one static binary
		return "https://github.com/jaegertracing/jaeger/releases/download/v" + v + "/jaeger-" + v + "-" + osName + "-" + ARCH + ".tar.gz"
	case "otelcol": // OpenTelemetry Collector contrib: has the `span` processor Jaeger's built-in collector lacks; .tar.gz on Windows too
		return "https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v" + v + "/otelcol-contrib_" + v + "_" + osName + "_" + ARCH + ".tar.gz"
	case "otel": // OpenTelemetry Java agent (a plain jar, not an archive)
		return "https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases/download/v" + v + "/opentelemetry-javaagent.jar"
	case "mitm": // mitmproxy's standalone build (`mbp mitm`): it has its own Python
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[ARCH]
		if OS == "mac" {
			osName = "macos"
			if ARCH == "arm64" {
				arch = ARCH
			}
		}
		return "https://downloads.mitmproxy.org/" + v + "/mitmproxy-" + v + "-" + osName + "-" + arch + "." + ext
	case "java": // Temurin JDK; the API redirects to the latest GA build of that major
		arch := "x64"
		if ARCH == "arm64" {
			arch = "aarch64"
		}
		return "https://api.adoptium.net/v3/binary/latest/" + v + "/ga/" + OS + "/" + arch + "/jdk/hotspot/normal/eclipse"
	case "node": // Node with its npm and npx, for the SDK playground
		plat, arch := osName, ARCH
		if OS == "windows" {
			plat = "win"
		}
		if ARCH == "amd64" {
			arch = "x64"
		}
		return "https://nodejs.org/dist/v" + v + "/node-v" + v + "-" + plat + "-" + arch + "." + ext
	case "pg": // zonky embedded-postgres: a jar wrapping a .txz with bin/{initdb,pg_ctl,postgres} + lib/ + share/
		arch := ARCH
		if ARCH == "arm64" {
			arch = "arm64v8"
		}
		a := "embedded-postgres-binaries-" + osName + "-" + arch
		return "https://repo1.maven.org/maven2/io/zonky/test/postgres/" + a + "/" + v + "/" + a + "-" + v + ".jar"
	}
	fail("unknown tool %s", name)
	return ""
}

func untar(archive, dest string) {
	f := must1(os.Open(archive))
	defer f.Close()
	var r io.Reader = f
	// "r:*": sniff gzip, otherwise plain. .txz goes through `tar -xJf` (Go has no xz).
	if strings.HasSuffix(archive, ".xz") || strings.HasSuffix(archive, ".txz") {
		f.Close()
		mkdirAll(dest)
		tarExe := "tar"
		if OS == "windows" { // not Git's GNU tar, which may be first on PATH: it reads C:/... as a remote host
			tarExe = filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
			dest = must1(filepath.EvalSymlinks(dest)) // it refuses to extract through a symlink
		}
		run(tarExe, "-xJf", archive, "-C", dest)
		return
	}
	if gz, err := gzip.NewReader(f); err == nil {
		defer gz.Close()
		r = gz
	} else {
		must1(f.Seek(0, io.SeekStart))
	}
	t := tar.NewReader(r)
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		must(err)
		// tarfile filter="data": skip anything outside dest, and device/fifo members
		name := filepath.Clean(h.Name)
		if name == "." || strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			continue
		}
		path := filepath.Join(dest, name)
		switch h.Typeflag {
		case tar.TypeDir:
			mkdirAll(path)
		case tar.TypeReg:
			mkdirAll(filepath.Dir(path))
			out := must1(os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(h.Mode)&0o777))
			_, err := io.Copy(out, t)
			out.Close()
			must(err)
		case tar.TypeSymlink:
			mkdirAll(filepath.Dir(path))
			os.Remove(path)
			must(os.Symlink(h.Linkname, path))
		case tar.TypeLink:
			mkdirAll(filepath.Dir(path))
			os.Remove(path)
			must(os.Link(filepath.Join(dest, filepath.Clean(h.Linkname)), path))
		}
	}
}

// extract unpacks a .zip/.jar or any tarball into dest; nested .txz members (zonky) are unpacked too.
func extract(archive, dest string) {
	if z, err := zip.OpenReader(archive); err == nil {
		defer z.Close()
		for _, e := range z.File {
			name := filepath.Clean(e.Name)
			if name == "." || strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
				continue
			}
			path := filepath.Join(dest, name)
			if e.FileInfo().IsDir() {
				mkdirAll(path)
				continue
			}
			mkdirAll(filepath.Dir(path))
			rc := must1(e.Open())
			out := must1(os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, e.Mode().Perm()|0o200))
			_, err := io.Copy(out, rc)
			out.Close()
			rc.Close()
			must(err)
		}
	} else {
		untar(archive, dest)
	}
	for _, inner := range must1(filepath.Glob(filepath.Join(dest, "*.txz"))) {
		untar(inner, dest)
		must(os.Remove(inner))
	}
}

// toolFile is the file name of exe: with .exe on Windows, but not for a jar.
func toolFile(exe string) string {
	if strings.HasSuffix(exe, ".jar") {
		return exe
	}
	return exe + EXE
}

// toolFind is the first file named toolFile(exe) anywhere under dest, or "".
func toolFind(dest, exe string) string {
	want := toolFile(exe)
	found := ""
	filepath.WalkDir(dest, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if !d.IsDir() && d.Name() == want {
			found = path
		}
		return nil
	})
	return found
}

// downloadTool returns the path of `exe` inside bin/<name>/<version>/, downloading +
// unpacking the pinned release once.
func downloadTool(name, exe string) string {
	dest := filepath.Join(BIN, name+"/"+TOOL_VERSIONS[name])
	if found := toolFind(dest, exe); found != "" {
		return found
	}
	url := toolURL(name)
	tmp := filepath.Join(BIN, name+"-"+TOOL_VERSIONS[name]+".part")
	mkdirAll(BIN)
	if exists(tmp) {
		fail("%s is already downloading (%s)", name, tmp)
	}
	logf("Downloading %s -> %s", url, dest)
	err := catch(func() {
		resp, e := (&http.Client{Timeout: 120 * time.Second}).Get(url)
		must(e)
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			fail("HTTP %d", resp.StatusCode)
		}
		f := must1(os.Create(tmp))
		_, e = io.Copy(f, resp.Body)
		f.Close()
		must(e)
		os.RemoveAll(dest)
		if strings.HasSuffix(exe, ".jar") { // a bare jar (otel agent): keep it whole, do not unzip it
			mkdirAll(dest)
			must(os.Rename(tmp, filepath.Join(dest, exe)))
		} else {
			extract(tmp, dest)
		}
	})
	if err != nil {
		os.RemoveAll(dest)
		os.Remove(tmp)
		fail("%s download failed: %s (%s)", name, url, err)
	}
	os.Remove(tmp)
	found := toolFind(dest, exe)
	if found == "" {
		fail("%s not found after unpacking %s into %s", toolFile(exe), url, dest)
	}
	return found
}

func javaOK(java string) bool {
	cmd := exec.Command(java, "-version")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil && stderr.Len() == 0 {
		return false
	}
	m := javaVersionRE.FindStringSubmatch(stderr.String())
	if m == nil {
		return false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	want, err := strconv.Atoi(TOOL_VERSIONS["java"])
	return err == nil && n >= want
}

// npmOK: some distros package node without npm, and the SDK playground needs all three.
func npmOK() bool {
	_, npm := exec.LookPath("npm")
	_, npx := exec.LookPath("npx")
	return npm == nil && npx == nil
}

// nodeEnsure makes `node`, `npm` and `npx` resolvable, for us and for what npm and npx start: when the node to use
// is not the one on PATH, its directory goes first on PATH.
func nodeEnsure() {
	node := tool("node", "")
	if p, err := exec.LookPath("node"); err != nil || p != node {
		must(os.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH")))
	}
}

// tool is the executable for `name`: $MBP_<NAME> override, else PATH (java only if >= the
// pinned major), else download. Postgres skips PATH: the data dir is bound to one major, so
// the binaries must stay the pinned ones (set MBP_PG=/path/to/bin to use your own cluster
// binaries). The otel agent jar is never on PATH (MBP_OTEL=<jar>), and
// mitm.py is written for the pinned mitmproxy.
// exe == "" means exe = name.
func tool(name, exe string) string {
	if exe == "" {
		exe = name
	}
	if p, _ := toolLocal(name, exe); p != "" {
		return p
	}
	return downloadTool(name, exe)
}

// TOOLS is every runtime and the executable (or jar) that stands for it.
var TOOLS = [][2]string{{"java", "java"}, {"caddy", "caddy"}, {"mailpit", "mailpit"}, {"pg", "pg_ctl"},
	{"jaeger", "jaeger"}, {"otelcol", "otelcol-contrib"}, {"otel", "opentelemetry-javaagent.jar"}, {"mitm", "mitmweb"}, {"node", "node"}}

// toolLocal is tool without the download: the path ("" when it is not on this machine yet) and where it comes from.
func toolLocal(name, exe string) (path, source string) {
	if override := os.Getenv("MBP_" + strings.ToUpper(name)); override != "" {
		if name == "pg" {
			return filepath.Join(override, exe+EXE), "env"
		}
		return override, "env"
	}
	if name != "pg" && name != "otel" && name != "mitm" {
		if p, err := exec.LookPath(exe); err == nil && (name != "java" || javaOK(p)) && (name != "node" || npmOK()) {
			return p, "PATH"
		}
	}
	return toolFind(filepath.Join(BIN, name+"/"+TOOL_VERSIONS[name]), exe), "download"
}
