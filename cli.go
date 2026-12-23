package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"text/template"
	"time"

	"github.com/spf13/cobra"
)

// --- CLI ---------------------------------------------------------------------------
//
// Command help lives on the commands themselves (cobra generates `mbp help`, every
// `-h`, and `mbp completion <shell>`); only the prose cobra cannot derive is here.

const rootLong = `mbp — run versioned Metabase instances natively (no Docker).

An instance id is a major like 60, a major-suffix like 61-2, or a dev instance name.
Browse https://<id>.metabase.localhost: a stopped instance starts on demand, and an
unknown id shows a create page with a version picker.

A dev instance is a checkout of the Metabase repo run from the EE uberjar it builds,
named after its branch; from "mbp dev <worktree>" on it behaves like any other
instance. Remote-sync is always on, read-write on main, against git/<id>.git.

Runtimes: java (>= %s), caddy, mailpit, jaeger, otelcol(-contrib) and node are taken from
PATH when present, else downloaded into %s. Postgres %s is always the downloaded
one (its data dir is bound to that major); so are the OpenTelemetry agent jar and mitmproxy. Override
any of them with MBP_JAVA / MBP_CADDY / MBP_MAILPIT / MBP_JAEGER / MBP_OTELCOL /
MBP_NODE / MBP_MITM / MBP_OTEL (a binary or jar) or MBP_PG (a bin dir). Jaeger UI/OTLP ports:
MBP_JAEGER_PORT (%d) / MBP_OTLP_PORT (%d).

State dir: %s`

func selftest() {
	// expected values from `printf %s <s> | cksum`; baked in so the selftest needs no cksum(1)
	for s, want := range map[string]uint32{"mbp-61": 3354479819, "mbp-66": 4030608049, "mbp-61-2": 1263431233} {
		if got := posixCksum([]byte(s)); got != want {
			fail("cksum mismatch for %s: %d != %d", s, got, want)
		}
	}
	if app := instancePort("61"); app != 4000+3354479819%900+100 {
		fail("instancePort(61) = %d", app)
	}
	vs := []string{"v1.65.8", "v1.65.10", "v1.66.0-beta", "v0.65.9"}
	slices.SortFunc(vs, func(a, b string) int { return slices.Compare(versionKey(a), versionKey(b)) })
	if !slices.Equal(vs, []string{"v0.65.9", "v1.65.8", "v1.65.10", "v1.66.0-beta"}) {
		fail("version_key sort: %v", vs)
	}
	if editionOf("v1.65.8") != "ee" || editionOf("v0.65.8") != "oss" || majorOf("v1.65.8") != 65 {
		fail("edition_of/major_of")
	}
	for _, t := range []struct {
		v, prefix string
		want      bool
	}{{"v1.64.8", "", true}, {"v1.64.8", "64", true}, {"v0.64.8", "64", true}, {"v1.64.8.4", "64.8", true},
		{"v1.64.13", "64.1", false}, {"v1.64.8", "6", false}, {"v1.64.8", "v1.64", true}, {"v0.64.8", "v1.64", false},
		{"v1.66.0-beta", "66.0", true}} {
		if matchesVersion(t.v, t.prefix) != t.want {
			fail("matches_version(%s, %q) != %v", t.v, t.prefix, t.want)
		}
	}
	slug := func(n string) string {
		n = cliWorktreePrefixRE.ReplaceAllString(strings.ToLower(n), "")
		return strings.Trim(cliDashesRE.ReplaceAllString(cliNonSlugRE.ReplaceAllString(n, "-"), "-"), "-")
	}
	if slug("worktree-debug-sync-logs") != "debug-sync-logs" || slug("Feature/Foo_Bar") != "feature-foo-bar" {
		fail("slug")
	}
	for _, v := range []string{"v1.66.2", "v1.66.0.6-beta", "v0.50.0-RC1", "v1.50.0-beta.1"} {
		for _, id := range []string{"66", "66-2"} {
			name := backupName(instanceDBName(id), v, time.Now())
			if b, ok := parseBackup(name); !ok || b.Version != v || b.ID != id {
				fail("parse_backup(%s) = %+v", name, b)
			}
			if _, ok := parseBackup(instanceDBName(id)); ok {
				fail("parse_backup took an app DB for a backup")
			}
		}
	}
	home := map[bool]string{true: `C:\Users\a b`, false: "C:/Users/a b"}[OS == "windows"]
	if got := fileURL(home + "/git/66.git"); got != "file:///C:/Users/a%20b/git/66.git" {
		fail("file_url(windows) = %s", got)
	}
	if got := fileURL("/Users/a/git/66.git"); got != "file:///Users/a/git/66.git" {
		fail("file_url(unix) = %s", got)
	}
	if validID("ls") || validID("no-such-dev") || !validID("65-1") {
		fail("valid_id")
	}
	// Every <id> command must be built with idCmd/withIDs: that is where id completion and
	// the existence check live, and an id nobody checked creates state for a typo.
	for _, c := range rootCmd().Commands() {
		if strings.Contains(c.Use, "<id") && c.ValidArgsFunction == nil {
			fail("command %q takes an id but was not built with idCmd/withIDs", c.Use)
		}
	}
	profile, _, _ := rootCmd().Find([]string{"profile"})
	if got, _ := profile.ValidArgsFunction(profile, []string{"66"}, ""); !slices.Equal(got, []string{"on", "off"}) {
		fail("completion of profile <id> = %v", got)
	}
	// catch() is what keeps a failing instance row from killing `mbp ls` and /api/state:
	// the row is built in a goroutine, where a panic never reaches recoverErr.
	if catch(func() { fail("boom") }) == nil {
		fail("catch did not recover a fail()")
	}
	if hostWithPort(443) != DOMAIN || hostWithPort(8443) != DOMAIN+":8443" {
		fail("host_with_port")
	}
	if p := httpsPorts(443); p[0] != 443 || p[1] != 8443 {
		fail("https_ports(443) = %v", p)
	}
	if p := httpsPorts(8444); p[0] != 8444 || p[1] != 443 || p[2] != 8443 || p[3] != 8445 {
		fail("https_ports(8444) = %v", p)
	}
	selftestTail()
	selftestLock()
	selftestAuth()
	selftestPremium()
	selftestScram()
	selftestTraces()
	selftestCreated()
	selftestSettings()
	fmt.Println("ok")
}

var (
	cliWorktreePrefixRE = regexp.MustCompile(`^worktree-`)
	cliNonSlugRE        = regexp.MustCompile(`[^a-z0-9-]`)
	cliDashesRE         = regexp.MustCompile(`-+`)
)

// cliJSON and cliFormat are set by the persistent --json and -f/--format flags, honoured by every listing command.
var (
	cliJSON   bool
	cliFormat string
)

// cliOut prints rows through the -f text/template (one line per row, as `go list -f` does), as JSON with
// --json, or else as the aligned columns cols picks. Templates and JSON see every field, by its Go name.
func cliOut[T any](rows []T, cols func(T) []string) {
	if cliFormat != "" {
		t, err := template.New("format").Parse(cliFormat)
		if err != nil {
			fail("-f: %v", err)
		}
		w := bufio.NewWriter(os.Stdout)
		for _, r := range rows {
			must(t.Execute(w, r))
			w.WriteString("\n")
		}
		must(w.Flush())
		return
	}
	if cliJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		must(enc.Encode(rows))
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 8, 2, ' ', 0)
	for _, r := range rows {
		fmt.Fprintf(w, "  %s\n", strings.Join(cols(r), "\t"))
	}
	must(w.Flush())
}

// arg returns args[i] or "" — the optional trailing [path] / [email] / [on|off].
func arg(args []string, i int) string {
	if i < len(args) {
		return args[i]
	}
	return ""
}

// cmd is the one-liner every command below is built from.
func cmd(use, short string, args cobra.PositionalArgs, run func(args []string)) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: args, SilenceUsage: true,
		Run: func(_ *cobra.Command, a []string) { run(a) }}
}

// completeArg completes the args after the id from what the command's Use says they are.
func completeArg(c *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
	var out []string
	switch use := arg(strings.Fields(c.Use), len(a)+1); use {
	case "[on|off]", "[stop]":
		out = strings.Split(strings.Trim(use, "[]"), "|")
	case "[path]":
		return nil, cobra.ShellCompDirectiveDefault // the shell's own file completion
	case "<version>", "[version]", "<version|major>":
		// Only downloaded jars: the registry takes 1 s, and fish completes while you type.
		for _, j := range jars() {
			out = append(out, j.Version)
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// completeBackups lists backups, but never starts Postgres for it.
func completeBackups(iid string, name func(Backup) string, skip []string) ([]string, cobra.ShellCompDirective) {
	var out []string
	if pgRunning() {
		for _, b := range backupsOf(iid) {
			if n := name(b); !slices.Contains(skip, n) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// withIDs completes an instance id as the first argument, with its pinned version as the
// description, and the later ones with completeArg. For a command that takes an id but cannot require an existing one (`login`
// also accepts a URL); everything else wants idCmd.
func withIDs(c *cobra.Command) *cobra.Command {
	c.ValidArgsFunction = func(cc *cobra.Command, a []string, s string) ([]string, cobra.ShellCompDirective) {
		if len(a) > 0 {
			return completeArg(cc, a, s)
		}
		var ids []string
		for _, i := range instancesList() {
			ids = append(ids, i.ID+"\t"+i.Version)
		}
		return ids, cobra.ShellCompDirectiveNoFileComp
	}
	return c
}

// idCmd is a command whose first argument is an *existing* instance id: it completes ids and
// rejects anything else. checkID belongs here rather than in each command's body, because an
// id nobody checked reaches instanceEnv() and gitRepo(), which create state for it -- `mbp env
// no-such` used to leave a bare git repo and an instance dir behind and then print an env for
// an instance that does not exist. The checkID calls deeper in still earn their keep: the
// dashboard reaches those paths without passing through a command.
func idCmd(use, short string, args cobra.PositionalArgs, run func(args []string)) *cobra.Command {
	return withIDs(cmd(use, short, args, func(a []string) {
		if len(a) > 0 {
			checkID(a[0])
		}
		run(a)
	}))
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{Use: "mbp", Short: "run versioned Metabase instances natively (no Docker)",
		Long:          fmt.Sprintf(rootLong, TOOL_VERSIONS["java"], BIN, TOOL_VERSIONS["pg"], JAEGER_UI, OTLP_HTTP, HOME),
		SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().BoolVar(&cliJSON, "json", false, "print listings as JSON instead of columns")
	root.PersistentFlags().StringVarP(&cliFormat, "format", "f", "", "print each row of a listing through this Go template, e.g. '{{.version}} {{.size}}'")
	root.MarkFlagsMutuallyExclusive("json", "format")
	root.PersistentPreRun = func(*cobra.Command, []string) { mkdirAll(HOME) }
	root.AddGroup(&cobra.Group{ID: "inst", Title: "Instance commands:"},
		&cobra.Group{ID: "jars", Title: "Jar commands:"},
		&cobra.Group{ID: "infra", Title: "Lifecycle / infra commands:"})

	add := func(group string, cs ...*cobra.Command) {
		for _, c := range cs {
			c.GroupID = group
			root.AddCommand(c)
		}
	}

	add("inst",
		idCmd("start <id> [version]", "start an instance (a new one at [version], e.g. v1.65.8) and wait until it is ready; mbp login <id> opens it logged in",
			cobra.RangeArgs(1, 2), func(a []string) {
				if len(a) == 2 {
					// a different version on an existing instance means migrations: that is upgrade's job
					if cur := instanceVersion(a[0], false); exists(instanceDir(a[0])) && cur != "" && cur != a[1] {
						fail("%s is on %s; to change it run: mbp upgrade %s %s", a[0], cur, a[0], a[1])
					} else if cur != a[1] {
						pinVersion(a[0], a[1])
					}
				}
				startInstance(a[0], false)
			}),
		idCmd("stop <id>", "stop an instance (and its SDK playground)", cobra.ExactArgs(1),
			func(a []string) { stopInstance(a[0]) }),
		idCmd("restart <id>", "stop an instance if it runs, and start it", cobra.ExactArgs(1),
			func(a []string) { stopInstance(a[0]); startInstance(a[0], false) }),
		idCmd("pin <id> <version>", "pin an instance to a version, e.g. v1.65.8 (next start)", cobra.ExactArgs(2),
			func(a []string) { pinVersion(a[0], a[1]) }),
		idCmd("reset <id>", "drop + recreate the instance's app DB, restart it", cobra.ExactArgs(1),
			func(a []string) { resetInstance(a[0], false) }),
		idCmd("rm <id>", "stop, drop its app DB, delete instances/<id> and git/<id>.git", cobra.ExactArgs(1),
			func(a []string) { removeInstance(a[0]) }),
		idCmd("build <id>", "force a dev instance's uberjar rebuild, restart it if running", cobra.ExactArgs(1),
			func(a []string) { devRebuild(a[0]) }),
		idCmd("profile <id> [on|off]", "OpenTelemetry tracing into the shared Jaeger (restarts the instance)",
			cobra.RangeArgs(1, 2), func(a []string) { profileCmd(a[0], arg(a, 1)) }),
		idCmd("mitm <id> [on|off]", "show the instance's outbound HTTP requests at https://mitm.metabase.localhost (restarts the instance)",
			cobra.RangeArgs(1, 2), func(a []string) { mitmCmd(a[0], arg(a, 1)) }),
		idCmd("repl <id> [on|off]", "a dev instance's socket REPL: no login, so off by default (applied on next start)",
			cobra.RangeArgs(1, 2), func(a []string) { replCmd(a[0], arg(a, 1)) }),
		idCmd("env <id>", "print the env vars the instance (would) start with, uncensored: env (mbp env <id>) <cmd>",
			cobra.ExactArgs(1), func(a []string) { fmt.Print(envLines(instanceEnv(a[0]))) }),
		idCmd("export <id> [path]", "serialization export", cobra.RangeArgs(1, 2),
			func(a []string) { doExport(a[0], arg(a, 1)) }),
		idCmd("import <id> [path]", "serialization import", cobra.RangeArgs(1, 2),
			func(a []string) { doImport(a[0], or(arg(a, 1), ".")) }),
		execCmd(), devCmd(), sdkCmd(), upgradeCmd(), restoreCmd(), backupsCmd(), tracesCmd(),
		withIDs(cmd("login <id|url> [email]", "open a JWT login for an instance", cobra.RangeArgs(1, 2),
			func(a []string) { loginCmd(a[0], or(arg(a, 1), "admin@example.com")) })),
	)
	add("jars", downloadCmd(), jarCmd(),
		versionsCmd(),
	)
	add("infra",
		cmd("status", "the infrastructure on one screen: services, jars, every setting and where it comes from",
			cobra.NoArgs, doStatus),
		cmd("ls", "list instances + state", cobra.NoArgs, listInstances),
		cmd("down", "stop all instances + pg + mailpit + jaeger + mitm + ui + caddy", cobra.NoArgs,
			func([]string) { downAll() }),
		uiCmd(),
		cmd("serve", "run the web UI in the foreground", cobra.NoArgs, func([]string) { serve() }),
		pgCmd(),
		cmd("tools", "show where each runtime comes from (PATH or bin/), downloading what is missing",
			cobra.NoArgs, listTools),
	)
	root.AddCommand(tokenCmd(),
		cmd("selftest", "check the port hash against `cksum`", cobra.NoArgs, func([]string) { selftest() }),
	)
	return root
}

// or is the `x if x else fallback` the optional trailing args need.
func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// --- commands with flags or their own subcommands ---------------------------------

func uiCmd() *cobra.Command {
	var open bool
	c := cmd("ui", "start the web UI and print a one-time login URL for it", cobra.NoArgs, func([]string) {
		ensureCaddy()
		url := uiLoginURL()
		if open {
			openURL(url)
		}
		fmt.Println(url)
	})
	c.Flags().BoolVar(&open, "open", false, "also open the URL in the browser")
	return c
}

func execCmd() *cobra.Command {
	c := idCmd("exec <id> [--jar <version|major>] [args...]",
		"run `java -jar <jar> <args>` with the instance's DB env; --jar runs another jar (downloaded if missing)",
		cobra.MinimumNArgs(1), func(a []string) {
			jar := ""
			if len(a) > 2 && a[1] == "--jar" { // by hand: flag parsing is off, the rest are the jar's
				jar = filepath.Join(HOME, "jars/"+downloadJar(a[2], "ee")+".jar")
				a = append(a[:1], a[3:]...)
			}
			execJar(a[0], jar, a[1:])
		})
	c.DisableFlagParsing = true // every arg after <id> is the jar's, not ours
	inner := c.Args             // ... so -h never reaches cobra's own help: catch it here, before the id check
	c.Args = func(cc *cobra.Command, a []string) error {
		if len(a) > 0 && (a[0] == "-h" || a[0] == "--help") {
			must(cc.Help())
			os.Exit(0)
		}
		return inner(cc, a)
	}
	return c
}

func devCmd() *cobra.Command {
	var as string
	c := cmd("dev [worktree]", "register a Metabase checkout as an instance, build its jar, start it",
		cobra.MaximumNArgs(1), func(a []string) {
			if len(a) == 0 {
				listDev()
				return
			}
			startInstance(devCreateID(a[0], as), false)
		})
	c.Long = c.Short + ".\n\nThe id is the branch name as a hostname label with a `worktree-` prefix dropped.\n" +
		"A backend change rebuilds only the backend (a few minutes); a frontend/ change rebuilds all.\n" +
		"But a backend edit usually needs no rebuild at all: with \"mbp repl <id> on\" a dev instance runs a Clojure\n" +
		"socket REPL (port in the start line and the dashboard's env tab), so reload the namespace in the running JVM\n" +
		"instead -- `nc localhost <port>` then (load-file \"<worktree>/src/metabase/foo.clj\"). State\n" +
		"captured at startup (Quartz jobs, the route handler, pools, defsetting) still needs a rebuild.\n" +
		"With no worktree, lists dev instances with branch, hash, dirty files and jar staleness."
	c.Flags().StringVar(&as, "as", "", "instance id to use instead of the branch name")
	return c
}

func upgradeCmd() *cobra.Command {
	var dryRun, yes bool
	c := idCmd("upgrade <id> <version>", "change a release instance's version (up or down), showing the migrations first",
		cobra.ExactArgs(2), func(a []string) { upgradeInstance(a[0], a[1], dryRun, yes) })
	c.Long = c.Short + ".\n\nThe target jar's own Liquibase lists what it will run at start and which changelog rows it " +
		"does not know. A downgrade runs the current jar's `migrate down` until it knows them all. The app DB is " +
		"copied to metabase_<id>__<old version>__<time> first."
	c.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show the plan, change nothing")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

func restoreCmd() *cobra.Command {
	var yes bool
	c := idCmd("restore <id> [version]", "undo an upgrade: put back the app DB copy it made, and the version it was on",
		cobra.RangeArgs(1, 2), func(a []string) { restoreInstance(a[0], arg(a, 1), yes) })
	c.Long = c.Short + ".\n\nTakes the newest copy, or the newest one of [version] (a name from `mbp backups` " +
		"works too).\nThe current app DB is dropped and the copy takes its place, so running it again goes one upgrade further back."
	ids := c.ValidArgsFunction
	c.ValidArgsFunction = func(cc *cobra.Command, a []string, s string) ([]string, cobra.ShellCompDirective) {
		if len(a) == 1 {
			return completeBackups(a[0], func(b Backup) string { return b.Version }, nil)
		}
		return ids(cc, a, s)
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

func backupsCmd() *cobra.Command {
	c := idCmd("backups [id]", "list the app DB copies upgrade made, newest first; `backups rm` deletes them",
		cobra.MaximumNArgs(1), func(a []string) {
			cliOut(backupsOf(arg(a, 0)), func(b Backup) []string {
				return []string{b.ID, b.Version, b.Time.Format("2006-01-02 15:04:05"), fmt.Sprintf("%d MB", b.SizeMB), b.DB}
			})
		})
	rm := cmd("rm <name>...", "delete backups, by the name in the last column of `mbp backups`", cobra.MinimumNArgs(1), removeBackups)
	rm.ValidArgsFunction = func(_ *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
		return completeBackups("", func(b Backup) string { return b.DB }, a)
	}
	c.AddCommand(rm)
	return c
}

func tracesCmd() *cobra.Command {
	var yes bool
	purge := cmd("purge", "delete the traces of every instance (they share one store) and restart Jaeger", cobra.NoArgs, func([]string) {
		if yes || confirm("Delete the traces of all instances? This cannot be undone.") {
			jaegerPurge()
		}
	})
	purge.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	c := &cobra.Command{Use: "traces", Short: "the traces in Jaeger; explore them at https://" + DOMAIN + "/traces"}
	c.AddCommand(purge)
	return c
}

func sdkCmd() *cobra.Command {
	var version string
	c := idCmd("sdk <id> [stop]", "embedding-sdk-playground (detached) at https://sdk-<id>.metabase.localhost",
		cobra.RangeArgs(1, 2), func(a []string) {
			if arg(a, 1) == "stop" {
				sdkStop(a[0])
			} else {
				sdkStart(a[0], version, true)
			}
		})
	c.Long = c.Short + ".\n\nMBP_SDK_PLAYGROUND=<dir> uses a local checkout (symlinked, hot-reloads) " +
		"instead of fetching upstream."
	c.Flags().StringVar(&version, "sdk-version", "", "SDK version to use instead of the instance's major")
	return c
}

func downloadCmd() *cobra.Command {
	var oss bool
	c := cmd("download <version|major>", "download a jar, e.g. v1.65.8, or 65 for the latest patch",
		cobra.ExactArgs(1), func(a []string) {
			downloadJar(a[0], map[bool]string{true: "oss", false: "ee"}[oss])
		})
	c.Flags().BoolVar(&oss, "oss", false, "download the OSS jar (v0.*) instead of EE")
	return c
}

// jarCmd prints how to run a jar outside any instance, one arg per line so `(mbp jar 67)` in fish (or
// `$(mbp jar 67)` in sh) splices it into a command: `env (mbp env 66) (mbp jar 67) migrate print`.
func jarCmd() *cobra.Command {
	var path bool
	c := cmd("jar <version|major>", "print the java command line that runs a jar (downloaded if missing), --path for the jar alone",
		cobra.ExactArgs(1), func(a []string) {
			j := filepath.Join(HOME, "jars/"+downloadJar(a[0], "ee")+".jar")
			argv := append([]string{tool("java", "")}, "-jar", j)
			if path {
				argv = []string{j}
			}
			fmt.Println(strings.Join(argv, "\n"))
		})
	c.ValidArgsFunction = completeArg
	c.Flags().BoolVar(&path, "path", false, "print only the jar's path")
	return c
}

func pgCmd() *cobra.Command {
	c := cmd("pg", "the script-managed Postgres at localhost:"+strconv.Itoa(PG_PORT), cobra.NoArgs, nil)
	c.Run = func(*cobra.Command, []string) { pgStatus() }
	psql := cmd("psql [args...]", "open psql against the cluster", cobra.ArbitraryArgs,
		func(a []string) { pgEnsure(); psql(a...) })
	psql.DisableFlagParsing = true // the flags are psql's
	c.AddCommand(
		cmd("start", "start the cluster", cobra.NoArgs, func([]string) { pgEnsure() }),
		cmd("stop", "stop the cluster", cobra.NoArgs, func([]string) { pgStop() }),
		cmd("status", "whether the cluster is running", cobra.NoArgs, func([]string) { pgStatus() }),
		psql,
		cmd("sql <statement>", "run one statement, tab-separated rows on stdout", cobra.MinimumNArgs(1), pgSQL),
	)
	return c
}

func tokenCmd() *cobra.Command {
	var iid string
	c := cmd("token <token>", "save the premium token that EE instances start with (applied on next start)", cobra.ExactArgs(1),
		func(a []string) { savePremiumToken(a[0], iid) })
	c.Flags().StringVar(&iid, "instance", "", "only for this instance; its token wins over the one for all")
	return c
}

// --- command bodies ---------------------------------------------------------------

func instanceState(i Instance) string {
	if i.Stopping {
		return "stopping"
	}
	if i.PID == 0 {
		return "stopped"
	}
	return fmt.Sprintf("running  %s (backend:%d)", i.URL, i.Port)
}

func listInstances([]string) {
	cliOut(instancesList(), func(i Instance) []string { return []string{i.ID, i.Version, instanceState(i)} })
}

// DevInstance is a row of `mbp dev`: the instance and its worktree's status.
type DevInstance struct {
	Instance
	DevStatus
}

func listDev() {
	var rows []DevInstance
	for _, i := range instancesList() {
		if i.Dev {
			rows = append(rows, DevInstance{i, devStatus(i.ID)})
		}
	}
	cliOut(rows, func(d DevInstance) []string {
		return []string{d.ID, d.Version, strings.Fields(instanceState(d.Instance))[0], d.Worktree}
	})
}

// versionsCmd lists downloaded jars, or with --all every published version (downloaded ones keep their size).
func versionsCmd() *cobra.Command {
	var all, latest, asc, oss, ee, long bool
	var since, n int
	c := cmd("versions [prefix]", "list downloaded jars (--all: every published version), newest first", cobra.MaximumNArgs(1),
		func(a []string) {
			prefix := ""
			if len(a) > 0 {
				prefix = a[0]
			}
			edition := "" // both
			if oss != ee {
				edition = map[bool]string{true: "oss", false: "ee"}[oss]
			}
			listVersions(prefix, all, edition, latest, since, asc, n, long)
		})
	c.Example = "  mbp versions -a 64      # every published 64\n  mbp versions -a 64.8    # 64.8, 64.8.1, ...\n  mbp versions -a v1.64   # EE only"
	c.Flags().BoolVarP(&all, "all", "a", false, "every published version, not only downloaded ones")
	c.Flags().BoolVar(&latest, "latest", false, "only the newest non-beta release of each major")
	c.Flags().IntVar(&since, "since", 0, "only majors >= this one, e.g. 54")
	c.Flags().BoolVar(&asc, "asc", false, "oldest first")
	c.Flags().IntVarP(&n, "n", "n", 0, "only the first n rows (after --asc)")
	c.Flags().BoolVar(&oss, "oss", false, "only OSS (v0.*)")
	c.Flags().BoolVar(&ee, "ee", false, "only EE (v1.*)")
	c.Flags().BoolVarP(&long, "long", "l", false, "also print the edition and the jar size")
	return c
}

// Release is a row of `mbp versions`: a published (or downloaded) version and where to get it.
type Release struct {
	Version, Edition string
	JarURL, Image    string
	Jar              *Jar `json:",omitempty"` // the downloaded jar; nil when it is not downloaded
}

// matchesVersion reports whether v starts with the whole components of prefix, as a Go version query
// does (`go get mod@v1.2`): "64" and "64.8" match both editions, "v1.64" only EE, "" everything.
func matchesVersion(v, prefix string) bool {
	if prefix == "" {
		return true
	}
	if !strings.HasPrefix(prefix, "v") {
		_, v, _ = strings.Cut(v, ".") // v1.64.8 -> 64.8
	}
	rest, ok := strings.CutPrefix(v, prefix)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == '-') // 64.1 is not 64.13; 66.0 is 66.0-beta
}

func listVersions(prefix string, all bool, edition string, latest bool, since int, asc bool, n int, long bool) {
	byVersion := map[string]*Release{}
	add := func(v string) *Release {
		if byVersion[v] == nil {
			byVersion[v] = &Release{Version: v, Edition: editionOf(v), JarURL: jarURL(v), Image: dockerImage(v)}
		}
		return byVersion[v]
	}
	for _, j := range jars() {
		add(j.Version).Jar = &j
	}
	if all {
		for _, v := range remoteVersions(edition) {
			add(v)
		}
	}
	vs := slices.Collect(maps.Keys(byVersion))
	slices.SortFunc(vs, func(a, b string) int { return slices.Compare(versionKey(b), versionKey(a)) }) // newest first
	rows := []Release{}
	seen := map[string]bool{}
	for _, v := range vs {
		k := versionKey(v) // [edition, major, ...]
		if len(k) < 2 || !matchesVersion(v, prefix) || k[1] < since || edition != "" && editionOf(v) != edition ||
			latest && (strings.Contains(v, "beta") || seen[fmt.Sprint(k[:2])]) {
			continue
		}
		seen[fmt.Sprint(k[:2])] = true
		rows = append(rows, *byVersion[v])
	}
	if asc {
		slices.Reverse(rows)
	}
	if n > 0 && n < len(rows) {
		rows = rows[:n]
	}
	if !long && !cliJSON && cliFormat == "" { // bare versions, one per line, for scripts
		for _, r := range rows {
			fmt.Println(r.Version)
		}
		return
	}
	cliOut(rows, func(r Release) []string {
		size := ""
		if r.Jar != nil {
			size = fmt.Sprintf("%d MB", r.Jar.SizeMB)
			if !r.Jar.Ready {
				size += "  (downloading)"
			}
		}
		return []string{r.Version, r.Edition, size}
	})
}

// Tool is a row of `mbp tools`: where a runtime resolves to.
type Tool struct{ Name, Path string }

func listTools([]string) {
	var rows []Tool
	for _, t := range TOOLS {
		rows = append(rows, Tool{t[0], tool(t[0], t[1])})
	}
	cliOut(rows, func(t Tool) []string { return []string{t.Name, t.Path} })
}

func devRebuild(iid string) {
	if !isDev(iid) {
		fail("%s runs a released jar; only dev instances (mbp dev <worktree>) are built", iid)
	}
	devBuild(iid, true)
	if instancePID(iid) != 0 {
		stopInstance(iid)
		startInstance(iid, false)
	}
}

func profileCmd(iid, onOff string) {
	switch onOff {
	case "on", "off":
		setProfiling(iid, onOff == "on")
	case "":
		if profiling(iid) {
			fmt.Println("tracing on — " + jaegerURL(iid))
		} else {
			fmt.Println("tracing off")
		}
	default:
		fail("usage: mbp profile <id> [on|off]")
	}
}

func mitmCmd(iid, onOff string) {
	switch onOff {
	case "on", "off":
		setMitm(iid, onOff == "on")
	case "":
		fmt.Println(map[bool]string{true: "on — " + mitmURL(iid), false: "off"}[mitmOn(iid)])
	default:
		fail("usage: mbp mitm <id> [on|off]")
	}
}

func replCmd(iid, onOff string) {
	switch onOff {
	case "on", "off":
		setRepl(iid, onOff == "on")
	case "":
		if replOn(iid) {
			fmt.Printf("on — nc localhost %d\n", replPort(iid))
		} else {
			fmt.Println("off")
		}
	default:
		fail("usage: mbp repl <id> [on|off]")
	}
}

func loginCmd(target, email string) {
	url := target
	if validID(target) {
		url = instanceURL(target)
	}
	login(url, email)
}

func pgStatus() {
	if pgRunning() {
		fmt.Printf("running on localhost:%d\n", PG_PORT)
	} else {
		fmt.Println("stopped")
	}
}

func pgSQL(args []string) {
	pgEnsure()
	for _, row := range pgQuery(strings.Join(args, " "), env("PGDATABASE", "")) {
		cells := make([]string, len(row))
		for i, v := range row {
			if v != nil {
				cells[i] = *v
			}
		}
		fmt.Println(strings.Join(cells, "\t"))
	}
}

func main() {
	if err := catch(func() { must(rootCmd().Execute()) }); err != nil {
		fmt.Fprintf(os.Stderr, "\033[31merror:\033[0m %s\n", err)
		os.Exit(1)
	}
}

// selftestCreated checks that the mail and trace links of an instance start at its creation.
func selftestCreated() {
	home := HOME
	defer func() { HOME = home }()
	HOME = must1(os.MkdirTemp("", "mbp-created"))
	defer os.RemoveAll(HOME)
	if u := mailURL("66"); strings.Contains(u, "after") {
		fail("mail_url of an instance that never started: %s", u)
	}
	sessionSecret("66")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	must(os.Chtimes(filepath.Join(instanceDir("66"), "session-secret"), at, at))
	if u := mailURL("66"); !strings.HasSuffix(u, url.QueryEscape(" after:"+at.UTC().Format(time.RFC3339))) {
		fail("mail_url: %s", u)
	}
	if u := jaegerURL("66"); !strings.Contains(u, fmt.Sprintf("&start=%d&end=", at.UnixMicro())) {
		fail("jaeger_url: %s", u)
	}
	at = time.Now().Add(-100 * time.Hour) // older than what Jaeger keeps
	must(os.Chtimes(filepath.Join(instanceDir("66"), "session-secret"), at, at))
	if time.Since(tracesSince("66")) > 73*time.Hour {
		fail("traces_since goes past the TTL")
	}
}

// selftestLock checks that lock keeps a second holder out until the first one is done.
func selftestLock() {
	home := HOME
	defer func() { HOME = home }()
	HOME = must1(os.MkdirTemp("", "mbp-lock"))
	defer os.RemoveAll(HOME)
	unlock := lock("x")
	got := make(chan func(), 1)
	go func() { got <- lock("x") }()
	select {
	case <-got:
		fail("lock: two holders at once")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case second := <-got:
		second()
	case <-time.After(5 * time.Second):
		fail("lock: not released")
	}
}

// selftestTail checks the `tail -F` replacement: the backlog first, then appended lines,
// and a half-written line held back until its newline lands.
func selftestTail() {
	path := filepath.Join(must1(os.MkdirTemp("", "mbp-tail")), "log")
	defer os.RemoveAll(filepath.Dir(path))
	writeFile(path, "old\none\ntwo\n") // from byte 4: "old" must not be sent
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(chan string, 8)
	go tailFollow(ctx, path, 4, func(l string) bool { lines <- strings.TrimRight(l, "\n"); return true })
	next := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(5 * time.Second):
			fail("tailFollow: timed out waiting for a line")
			return ""
		}
	}
	if a, b := next(), next(); a != "one" || b != "two" {
		fail("tailFollow backlog: %q %q", a, b)
	}
	f := must1(os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644))
	defer f.Close()
	must1(f.WriteString("thr")) // a partial line must not be sent yet
	select {
	case l := <-lines:
		fail("tailFollow sent a partial line: %q", l)
	case <-time.After(600 * time.Millisecond):
	}
	must1(f.WriteString("ee\n"))
	if l := next(); l != "three" {
		fail("tailFollow follow: %q", l)
	}
}
