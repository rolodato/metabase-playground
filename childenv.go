package main

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// --- the environment of what mbp starts --------------------------------------------
// Nothing inherits the shell's, which can hold secrets: not Metabase, the services, the SDK app or `mbp serve`. Only what
// the user runs in the foreground does (a plugin, psql) and git, which is asked for a login.

// hostEnv names what any program needs from the machine: paths, the user, the locale.
var hostEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ", "LANG", "LANGUAGE", "JAVA_HOME",
	"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", // Caddy keeps its CA under the first
	// Windows
	"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "TEMP", "TMP", "USERPROFILE", "HOMEDRIVE", "HOMEPATH",
	"USERNAME", "APPDATA", "LOCALAPPDATA", "ProgramData", "ProgramFiles"}

// childEnv is hostEnv and the LC_* from this process, plus extra, in exec.Cmd form.
func childEnv(extra map[string]string) []string {
	out := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "LC_") || slices.ContainsFunc(hostEnv, func(h string) bool {
			return h == k || runtime.GOOS == "windows" && strings.EqualFold(h, k)
		}) {
			out = append(out, kv)
		}
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// shellVars is the named variables that are set in this process, also when empty.
func shellVars(names ...string) map[string]string {
	env := map[string]string{}
	for _, k := range names {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	return env
}

// toolEnv is what the programs that build and download (go, npm) need on top of hostEnv.
func toolEnv() map[string]string {
	return shellVars("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
		"GOROOT", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "GOPROXY", "GOTOOLCHAIN")
}

// serveEnv is what `mbp serve` needs on top of hostEnv: it runs mbp's code, so mbp's settings (not the GitHub token, which
// only the CLI uses), and it downloads, compiles its new source, and opens the browser.
func serveEnv() map[string]string {
	env := toolEnv()
	names := []string{"MBP_SELF", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR",
		"XDG_CURRENT_DESKTOP", "XDG_DATA_DIRS", "BROWSER"}
	for _, s := range settings() {
		if s.Env != "" && s.Env != "GH_TOKEN" && s.Env != "GITHUB_TOKEN" {
			names = append(names, s.Env)
		}
	}
	maps.Copy(env, shellVars(names...))
	return env
}

func userEnvFile(iid string) string { return filepath.Join(instanceDir(iid), "env") }

// userEnv is what `-e` saved for the instance.
func userEnv(iid string) map[string]string {
	env := map[string]string{}
	if exists(userEnvFile(iid)) {
		for _, line := range strings.Split(readFile(userEnvFile(iid)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				env[k] = v
			}
		}
	}
	return env
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ownEnvRE is what mbp also acts on itself: with another value, it would back up, reset or poll something else than
// what Metabase uses.
var ownEnvRE = regexp.MustCompile(`^MB_(DB_(TYPE|DBNAME|HOST|PORT|USER|PASS|FILE|CONNECTION_URI)|JETTY_PORT)$`)

// parseEnvFlags reads the values of -e: NAME=value, NAME (the value it has in the shell), or NAME= (remove it: "").
func parseEnvFlags(flags []string) map[string]string {
	env := map[string]string{}
	for _, f := range flags {
		k, v, ok := strings.Cut(f, "=")
		switch {
		case !envNameRE.MatchString(k):
			fail("-e %s: %q is not a variable name", k, k)
		case ownEnvRE.MatchString(k):
			fail("-e %s: mbp sets this variable itself", k)
		case k == "MB_PREMIUM_EMBEDDING_TOKEN":
			fail("-e %s: use mbp token <token> -n <name>", k)
		}
		if !ok {
			if v = os.Getenv(k); v == "" {
				fail("-e %s: it is not set in your shell; to set a value: -e %s=value", k, k)
			}
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			fail("-e %s: the value has more than one line", k)
		}
		env[k] = v
	}
	return env
}

// saveUserEnv merges what parseEnvFlags returned into the variables of the instance.
func saveUserEnv(iid string, changes map[string]string) {
	if len(changes) == 0 {
		return
	}
	env := userEnv(iid)
	for k, v := range changes {
		if env[k] = v; v == "" {
			delete(env, k)
		}
	}
	path := userEnvFile(iid)
	mkdirAll(filepath.Dir(path))
	must(os.WriteFile(path, []byte(envLines(env)), 0o600)) // it can hold secrets
}

// envFlag adds -e/--env to c. StringArray, not StringSlice: a value can have commas.
func envFlag(c *cobra.Command) *[]string {
	flags := c.Flags().StringArrayP("env", "e", nil, "set an environment variable, and keep it for later starts: `NAME=value`, "+
		"NAME to take the value from your shell, or NAME= to remove it; repeatable")
	must(c.RegisterFlagCompletionFunc("env", cobra.NoFileCompletions))
	return flags
}

func restartCmd() *cobra.Command {
	var env *[]string
	c := instanceCmd("restart", "Restart an instance, for example to apply its config file", cobra.NoArgs,
		func(iid string, _ []string) {
			changes := parseEnvFlags(*env)
			stopInstance(iid)
			saveUserEnv(iid, changes)
			startInstance(iid, false)
		})
	env = envFlag(c)
	return doc(c, "", "  mbp restart -e MB_JDBC_DATA_WAREHOUSE_MAX_CONNECTION_POOL_SIZE=1\n"+
		"  mbp restart -e MB_JDBC_DATA_WAREHOUSE_MAX_CONNECTION_POOL_SIZE=   # remove it")
}

// selftestChildEnv checks that no child gets anything else of the shell, and what -e saves.
func selftestChildEnv() {
	home := HOME
	HOME = must1(os.MkdirTemp("", "mbp-env"))
	defer func() { os.RemoveAll(HOME); HOME = home }()
	must(os.Setenv("MBP_SELFTEST_SECRET", "s3=a,b"))
	defer os.Unsetenv("MBP_SELFTEST_SECRET")

	got := childEnv(map[string]string{"A": "1"})
	if !slices.Contains(got, "A=1") || !slices.ContainsFunc(got, func(kv string) bool { return strings.EqualFold(kv[:5], "PATH=") }) {
		fail("a child lacks a variable: %d", len(got))
	}
	for _, env := range [][]string{got, childEnv(toolEnv()), childEnv(serveEnv())} {
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "MBP_SELFTEST_SECRET=") }) {
			fail("a child inherits the shell's environment")
		}
	}

	saveUserEnv("66", parseEnvFlags([]string{"A=1", "B=x=y, z", "MBP_SELFTEST_SECRET"}))
	saveUserEnv("66", parseEnvFlags([]string{"A=", "C=3"}))
	if got := envLines(userEnv("66")); got != "B=x=y, z\nC=3\nMBP_SELFTEST_SECRET=s3=a,b\n" {
		fail("-e saved %q", got)
	}
	for _, bad := range []string{"", "=1", "a b=1", "MBP_SELFTEST_UNSET", "A=1\nB=2", "MB_DB_HOST=x", "MB_JETTY_PORT=1", "MB_PREMIUM_EMBEDDING_TOKEN=x"} {
		if catch(func() { parseEnvFlags([]string{bad}) }) == nil {
			fail("-e took %q", bad)
		}
	}
	parseEnvFlags([]string{"MB_DB_QUERY_TIMEOUT_MINUTES=1"})
}
