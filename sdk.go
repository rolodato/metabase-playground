package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// --- SDK playground ----------------------------------------------------------------

// the playground that mbp ships: a small Vite app, and the SSO server that signs its logins
//
//go:embed sdk-playground
var SDK_PLAYGROUND embed.FS

var SDK_PLAYGROUND_FORK = filepath.Join(filepath.Dir(SCRIPT_DIR), "embedding-sdk-playground") // sibling checkout, used whenever present
var SDK_PLAYGROUND_LOCAL = sdkPlaygroundLocal()                                               // a local checkout to use instead (symlinked, hot-reloads)

func sdkPlaygroundLocal() string {
	// MBP_SDK_PLAYGROUND set to the empty string forces the one in mbp, so LookupEnv, not env().
	if v, ok := os.LookupEnv("MBP_SDK_PLAYGROUND"); ok {
		return v
	}
	if sdkIsDir(SDK_PLAYGROUND_FORK) {
		return SDK_PLAYGROUND_FORK
	}
	return ""
}

func sdkIsDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func sdkIsFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// sdkPorts gives the (frontend, sso backend) ports; derived from the instance port.
func sdkPorts(iid string) (int, int) {
	app := instancePort(iid)
	return 6000 + app - 4000, 7000 + app - 4000
}

func sdkOrigin(iid string) string { return fmt.Sprintf("https://sdk-%s.%s", iid, uiHost()) }

func addSDKRoutes(iid string) {
	fe, be := sdkPorts(iid)
	addSimpleRoute("svc-sdk-"+iid, fmt.Sprintf("sdk-%s.%s", iid, DOMAIN), fe, false)
	addSimpleRoute("svc-sdk-api-"+iid, fmt.Sprintf("sdk-api-%s.%s", iid, DOMAIN), be, false)
	ensureCatchall() // routes append, so the catch-all must be moved back to last
}

// sdkBundled names the shipped playground for the .mbp-local marker; it changes with its files, so that an update of mbp
// replaces the copies.
func sdkBundled(files fs.FS) string {
	var all []byte
	must(fs.WalkDir(files, ".", func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			all = append(append(all, p...), must1(fs.ReadFile(files, p))...)
		}
		return err
	}))
	return fmt.Sprintf("bundled %d", posixCksum(all))
}

// sdkPlaygroundPrepare makes the per-instance playground dir ready for `npm install`. Normally a
// copy of the shipped one; with MBP_SDK_PLAYGROUND only package.json + lockfile are copied from
// that checkout (the rest is symlinked in afterwards by sdkPlaygroundLink: npm's resolver crashes
// on symlinks in the project root).
func sdkPlaygroundPrepare(sdkDir string) {
	marker := filepath.Join(sdkDir, ".mbp-local")
	files := must1(fs.Sub(SDK_PLAYGROUND, "sdk-playground"))
	want := sdkBundled(files)
	if SDK_PLAYGROUND_LOCAL != "" {
		want = must1(filepath.Abs(SDK_PLAYGROUND_LOCAL))
	}
	have := ""
	if exists(marker) {
		have = strings.TrimSpace(readFile(marker))
	}
	if sdkIsDir(sdkDir) && want != have {
		logf("Playground source changed (%s -> %s); recreating %s", or(have, "unknown"), want, sdkDir)
		must(os.RemoveAll(sdkDir))
	}
	if SDK_PLAYGROUND_LOCAL == "" {
		if !sdkIsDir(sdkDir) {
			must(os.CopyFS(sdkDir, files))
			writeFile(marker, want)
		}
		return
	}
	if !sdkIsFile(filepath.Join(want, "package.json")) {
		fail("MBP_SDK_PLAYGROUND=%s has no package.json", want)
	}
	mkdirAll(sdkDir)
	ents, err := os.ReadDir(sdkDir)
	must(err)
	for _, e := range ents { // drop the links so npm doesn't see them; sdkPlaygroundLink recreates them
		if e.Type()&os.ModeSymlink != 0 {
			must(os.Remove(filepath.Join(sdkDir, e.Name())))
		}
	}
	for _, name := range []string{"package.json", "package-lock.json"} { // the lockfile matters: without it npm's peer resolver can crash
		if sdkIsFile(filepath.Join(want, name)) && !exists(filepath.Join(sdkDir, name)) {
			sdkCopyFile(filepath.Join(want, name), filepath.Join(sdkDir, name))
		}
	}
	writeFile(marker, want)
}

var SDK_LOCAL_KEEP = set("package.json", "package-lock.json", "yarn.lock", "node_modules", ".env", ".git", ".mbp-local")

// sdkPlaygroundLink symlinks everything from the local checkout except what stays per instance
// (deps, env, lockfiles).
func sdkPlaygroundLink(sdkDir string) {
	if SDK_PLAYGROUND_LOCAL == "" {
		return
	}
	want := must1(filepath.Abs(SDK_PLAYGROUND_LOCAL))
	ents, err := os.ReadDir(want)
	must(err)
	for _, e := range ents {
		name := e.Name()
		if SDK_LOCAL_KEEP[name] {
			continue
		}
		if _, err := os.Lstat(filepath.Join(sdkDir, name)); err == nil {
			continue
		}
		must(os.Symlink(filepath.Join(want, name), filepath.Join(sdkDir, name)))
	}
}

func sdkPidfile(iid string) string { return filepath.Join(instanceDir(iid), "sdk.pid") }

func sdkRunning(iid string) bool {
	fe, _ := sdkPorts(iid)
	return readPid(sdkPidfile(iid)) != 0 || portInUse(fe)
}

// sdkStart runs a detached playground for one instance (pid in instances/<name>/sdk.pid, log in
// sdk.log); no-op if running.
func sdkStart(iid, version string, doOpen bool) {
	if sdkRunning(iid) { // recreating/relinking under a live vite deletes its node_modules
		if doOpen {
			openURL(sdkOrigin(iid))
		}
		return
	}
	nodeEnsure()
	sdkDir := filepath.Join(instanceDir(iid), "sdk-playground")
	if instancePID(iid) == 0 {
		warnf("metabase-%s is not running; start it with: mbp restart -n %s", iid, iid)
	}
	sdkPlaygroundPrepare(sdkDir) // may recreate sdkDir, so the node_modules check below comes after it
	if version == "" && !sdkIsDir(filepath.Join(sdkDir, "node_modules")) {
		major := instanceMajor(iid)
		out, err := exec.Command("npm", "view", "@metabase/embedding-sdk-react", "dist-tags", "--json").Output()
		must(err)
		tags := map[string]string{}
		must(json.Unmarshal(out, &tags))
		version = fmt.Sprintf("0.%d.0", major)
		for _, t := range []string{fmt.Sprintf("%d-stable", major), fmt.Sprintf("%d-beta", major), fmt.Sprintf("%d-alpha", major)} {
			if v, ok := tags[t]; ok {
				version = v
				break
			}
		}
	}
	if !sdkIsDir(filepath.Join(sdkDir, "node_modules")) {
		logf("Installing the SDK playground's npm packages -> %s", filepath.Join(sdkDir, "node_modules"))
		runIn(sdkDir, "npm", "install")
	}
	if version != "" {
		logf("Installing @metabase/embedding-sdk-react@%s from npm -> %s", version, filepath.Join(sdkDir, "node_modules"))
		runIn(sdkDir, "npm", "install", "@metabase/embedding-sdk-react@"+version)
	}
	sdkPlaygroundLink(sdkDir)
	fe, be := sdkPorts(iid)
	ensureCaddy() // before the URLs below: it picks the HTTPS port
	addSDKRoutes(iid)
	logf("SDK playground for metabase-%s -> %s (vite:%d, sso:%d, log: %s)", iid, sdkOrigin(iid), fe, be, filepath.Join(sdkDir, "sdk.log"))
	pid := spawn([]string{"npx", "concurrently", "--kill-others", "npx tsx --watch src/server/server.ts",
		"npx vite --host 127.0.0.1 --port " + strconv.Itoa(fe) + " --strictPort"},
		filepath.Join(sdkDir, "sdk.log"), sdkPidfile(iid), map[string]string{ // these win over a .env in sdkDir
			"VITE_APP_METABASE_INSTANCE_URL": instanceURL(iid),
			"VITE_APP_BACKEND_URL":           fmt.Sprintf("https://sdk-api-%s.%s", iid, uiHost()),
			"METABASE_JWT_SHARED_SECRET":     jwtSecret(),
			"PORT":                           strconv.Itoa(be)}, sdkDir)
	for i := 0; i < 60; i++ {
		if portInUse(fe) || !pidAlive(pid) {
			break
		}
		time.Sleep(time.Second)
	}
	if !pidAlive(pid) {
		fail("SDK playground for metabase-%s exited; see %s", iid, filepath.Join(sdkDir, "sdk.log"))
	}
	if doOpen {
		openURL(sdkOrigin(iid))
	}
}

func sdkStop(iid string) {
	if pid := readPid(sdkPidfile(iid)); pid != 0 {
		killTree(pid) // vite/tsx/esbuild live under `npx concurrently`, so take the tree
	}
	killPidfile(sdkPidfile(iid), 0)
}

// --- small local helpers -----------------------------------------------------------

func sdkCopyFile(src, dst string) {
	in := must1(os.Open(src))
	defer in.Close()
	st := must1(in.Stat())
	out := must1(os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm()))
	defer out.Close()
	must1(io.Copy(out, in))
}
