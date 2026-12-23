package main

// mitm.go — `mbp mitm`: the outbound HTTP(S) requests of the instances, with headers and bodies, in one shared
// mitmproxy at https://mitm.metabase.localhost. An instance's JVM gets a port of it as its proxy, and a truststore with
// its CA. mitm.py, which runs in mitmproxy, opens these ports and writes the instance's name on each request.

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

var (
	MITM_WEB = envInt("MBP_MITM_PORT", 8127)
	MITM_DIR = filepath.Join(HOME, "mitm") // the CA, truststore, config.yaml, mbp.py, instances.json, mitm.log, mitm.pid

	//go:embed mitm.py
	MITM_PY string
)

// mitmPort is the proxy port of an instance, in the 9000+ range alongside the 4000+ backend ports.
func mitmPort(iid string) int { return 9000 + instancePort(iid) - 4000 }

// mitmURL is mitmproxy's page filtered on this instance's requests: mitm.py writes the name in the comment.
func mitmURL(iid string) string {
	return "https://mitm." + uiHost() + "/#/flows?s=" + url.PathEscape(`~comment "^`+iid+`$"`)
}

// mitmOn reports whether this instance's requests go through mitmproxy (marker file instances/<name>/mitm).
func mitmOn(iid string) bool { return exists(filepath.Join(instanceDir(iid), "mitm")) }

// setMitm turns it on or off, and restarts the instance if it runs.
func setMitm(iid string, on bool) {
	checkName(iid)
	m := filepath.Join(instanceDir(iid), "mitm")
	if on {
		mkdirAll(instanceDir(iid))
		writeFile(m, "")
	} else if exists(m) {
		must(os.Remove(m))
	}
	logf("metabase-%s mitm %s", iid, map[bool]string{true: "on: " + mitmURL(iid), false: "off"}[on])
	if instancePID(iid) != 0 {
		stopInstance(iid)
		startInstance(iid, false)
	}
	mitmChanged()
}

func mitmStop() { killPidfile(filepath.Join(MITM_DIR, "mitm.pid"), 5*time.Second) }

// mitmChanged is for after an instance turned it off, or was removed: the last one stops mitmproxy.
func mitmChanged() {
	if mitmSync() == 0 {
		mitmStop()
	}
}

// mitmSync tells mitm.py which instances have it on, and returns how many.
func mitmSync() int {
	ports := map[string]string{}
	for _, m := range must1(filepath.Glob(filepath.Join(HOME, "instances/*/mitm"))) {
		iid := filepath.Base(filepath.Dir(m))
		ports[strconv.Itoa(mitmPort(iid))] = iid
	}
	must(os.MkdirAll(MITM_DIR, 0o700))
	conf := filepath.Join(MITM_DIR, "instances.json")
	writeFile(conf+".tmp", string(must1(json.Marshal(map[string]any{"ports": ports}))))
	must(os.Rename(conf+".tmp", conf)) // whole: mitm.py reads it at any time
	return len(ports)
}

// trustStore writes ts, once: the running JDK's cacerts plus `cert`.
func trustStore(ts, alias, cert string) {
	if exists(ts) { // ponytail: rebuilt only when missing; delete it after switching JDKs
		return
	}
	jbin := filepath.Dir(must1(filepath.EvalSymlinks(tool("java", ""))))
	src := must1(os.ReadFile(filepath.Join(jbin, "../lib/security/cacerts")))
	must(os.WriteFile(ts+".tmp", src, 0o644)) // a nix/brew JDK ships cacerts read-only
	run(filepath.Join(jbin, "keytool"+EXE), "-importcert", "-noprompt", "-alias", alias, "-file", cert,
		"-keystore", ts+".tmp", "-storepass", "changeit")
	must(os.Rename(ts+".tmp", ts))
}

// proxyJavaOpts sends the JVM's HTTPS through a local proxy, whose certificate is in the truststore ts.
func proxyJavaOpts(port int, ts string) []string {
	return []string{"-Dhttps.proxyHost=127.0.0.1", fmt.Sprintf("-Dhttps.proxyPort=%d", port),
		fmt.Sprintf("-Dhttp.nonProxyHosts=localhost|127.*|*.%s", DOMAIN),
		"-Djavax.net.ssl.trustStore=" + ts, "-Djavax.net.ssl.trustStorePassword=changeit"}
}

func mitmJavaOpts(iid string) []string {
	return append(proxyJavaOpts(mitmPort(iid), filepath.Join(MITM_DIR, "truststore")),
		"-Dhttp.proxyHost=127.0.0.1", fmt.Sprintf("-Dhttp.proxyPort=%d", mitmPort(iid)))
}

// mitmEnsure starts mitmproxy unless it runs, and returns once its page answers and the truststore has its CA.
func mitmEnsure() {
	defer lock("mitm")()
	mitmSync()
	if !portInUse(MITM_WEB) {
		py := filepath.Join(MITM_DIR, "mbp.py")
		writeFile(py, MITM_PY)
		// JSON is YAML. A file, because the password (our token) would be visible in the arguments. mode: mitm.py sets it.
		must(os.WriteFile(filepath.Join(MITM_DIR, "config.yaml"), must1(json.Marshal(map[string]any{
			"scripts": []string{py}, "mode": []string{},
			"web_host": "127.0.0.1", "web_port": MITM_WEB, "web_open_browser": false, "web_password": secret("token")})), 0o600))
		logf("Starting mitmproxy (web:%d)", MITM_WEB)
		spawn([]string{tool("mitm", "mitmweb"), "--set", "confdir=" + MITM_DIR}, filepath.Join(MITM_DIR, "mitm.log"), filepath.Join(MITM_DIR, "mitm.pid"), nil, "")
		mitmWait(MITM_WEB)
	}
	trustStore(filepath.Join(MITM_DIR, "truststore"), "mbp-mitm", filepath.Join(MITM_DIR, "mitmproxy-ca-cert.pem"))
}

func mitmWait(port int) {
	for end := time.Now().Add(30 * time.Second); !portInUse(port); time.Sleep(100 * time.Millisecond) { // it unpacks itself first on Linux and Windows
		if time.Now().After(end) {
			fail("mitmproxy does not answer on port %d, see %s", port, filepath.Join(MITM_DIR, "mitm.log"))
		}
	}
}

// mitmProxy is the authProxies entry: mitmproxy wants the token as Bearer, and needs its own cookies for what the page changes.
func mitmProxy() *httputil.ReverseProxy {
	p := authProxy(MITM_WEB)
	auth := p.Rewrite
	p.Rewrite = func(r *httputil.ProxyRequest) {
		auth(r)
		r.Out.Header.Set("Authorization", "Bearer "+secret("token"))
		for _, c := range r.In.Cookies() {
			if c.Name != authCookie {
				r.Out.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value, Quoted: c.Quoted})
			}
		}
	}
	return p
}
