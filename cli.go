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

Commands work on the instance "default"; -n <name> (or MBP_INSTANCE) names another one.
mbp start creates it when it does not exist. Browse https://<name>.metabase.localhost:
a stopped instance has a start button, and an unknown name a create page with a version picker.

Remote-sync is always on, read-write on main, against git/<name>.git.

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
	for _, v := range []string{"v1.66.2", "v1.66.0.6-beta", "v0.50.0-RC1", "v1.50.0-beta.1"} {
		for _, id := range []string{"66", "66-2", "ticket-65340"} {
			name := backupName(instanceDBName(id), v, time.Now())
			if b, ok := parseBackup(name); !ok || b.Version != v || b.Name != id {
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
	selftestNames()
	profile, _, _ := rootCmd().Find([]string{"profile"})
	if got, _ := profile.ValidArgsFunction(profile, nil, ""); !slices.Equal(got, []string{"on", "off"}) {
		fail("completion of profile = %v", got)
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
	selftestGitRepo()
	fmt.Println("ok")
}

var ()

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

// completeArg completes the args from what the command's Use says they are.
func completeArg(c *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
	var out []string
	switch use := arg(strings.Fields(c.Use), len(a)+1); use {
	case "[on|off]", "[stop]":
		out = strings.Split(strings.Trim(use, "[]"), "|")
	case "[path]":
		return nil, cobra.ShellCompDirectiveDefault // the shell's own file completion
	case "<version>", "[version]":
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

// nameFlag adds -n/--name to c, completed with the instances and their versions.
func nameFlag(c *cobra.Command, iid *string, def, usage string) {
	c.Flags().StringVarP(iid, "name", "n", def, usage)
	must(c.RegisterFlagCompletionFunc("name", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		var ids []string
		for _, i := range instanceNames() {
			ids = append(ids, i+"\t"+instanceVersion(i))
		}
		return ids, cobra.ShellCompDirectiveNoFileComp
	}))
}

// anyInstanceCmd is a command about one instance, which may not exist: the one of -n, else MBP_INSTANCE, else `default`.
func anyInstanceCmd(use, short string, args cobra.PositionalArgs, run func(iid string, args []string)) *cobra.Command {
	var iid string
	c := cmd(use, short, args, func(a []string) { checkName(iid); run(iid, a) })
	c.Args = func(cc *cobra.Command, a []string) error {
		if err := args(cc, a); err != nil {
			return fmt.Errorf("%w; usage: mbp %s [-n <name>]", err, use)
		}
		return nil
	}
	c.ValidArgsFunction = completeArg
	nameFlag(c, &iid, env("MBP_INSTANCE", "default"), "instance name")
	return c
}

// instanceCmd is an anyInstanceCmd that needs the instance to exist. The check belongs here rather than in each command's
// body, because an unknown name that reaches instanceEnv() and gitRepo() gets state created for it.
func instanceCmd(use, short string, args cobra.PositionalArgs, run func(iid string, args []string)) *cobra.Command {
	return anyInstanceCmd(use, short, args, func(iid string, a []string) {
		if !instanceExists(iid) {
			fail("no instance %s; to create it: mbp start -n %s", iid, iid)
		}
		run(iid, a)
	})
}

// destroyCmd is an instanceCmd that asks first, because -n is easy to forget.
func destroyCmd(use, short, loses string, run func(iid string)) *cobra.Command {
	var yes bool
	c := instanceCmd(use, short, cobra.NoArgs, func(iid string, _ []string) {
		if !yes && !confirm(fmt.Sprintf("mbp %s: metabase-%s (%s) loses %s. Continue?", use, iid, instanceVersion(iid), loses)) {
			fail("aborted")
		}
		run(iid)
	})
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

// startCmd starts the instance, after creating it when it does not exist.
func startCmd(iid string, a []string) {
	want, cur := arg(a, 0), instanceVersion(iid)
	if cur == "" {
		version := resolveVersion(want)
		requirePremiumToken(iid, version)
		pinVersion(iid, version)
	} else if !matchesVersion(cur, want) { // a different version means migrations: that is upgrade's job
		fail("%s is on %s; to change it: mbp upgrade %s -n %s; for another instance: mbp start %s -n <new name>", iid, cur, want, iid, want)
	}
	startInstance(iid, false)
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
		anyInstanceCmd("start [version]", "start an instance, or create it (at 66, 66.2, v1.66.2; default: the latest release), and wait until it is ready",
			cobra.MaximumNArgs(1), startCmd),
		instanceCmd("stop", "stop an instance (and its SDK playground)", cobra.NoArgs,
			func(iid string, _ []string) { stopInstance(iid) }),
		instanceCmd("restart", "stop an instance if it runs, and start it", cobra.NoArgs,
			func(iid string, _ []string) { stopInstance(iid); startInstance(iid, false) }),
		instanceCmd("pin <version>", "pin an instance to a version, e.g. v1.65.8 (next start)", cobra.ExactArgs(1),
			func(iid string, a []string) {
				pinVersion(iid, resolveVersion(inEdition(a[0], editionOf(instanceVersion(iid)))))
			}),
		destroyCmd("reset", "drop + recreate the instance's app DB, restart it", "its app DB",
			func(iid string) { resetInstance(iid, false) }),
		destroyCmd("rm", "stop, drop its app DB, delete instances/<name> and git/<name>.git", "its app DB, config, logs and git repo", removeInstance),
		instanceCmd("profile [on|off]", "OpenTelemetry tracing into the shared Jaeger (restarts the instance)",
			cobra.MaximumNArgs(1), func(iid string, a []string) { profileCmd(iid, arg(a, 0)) }),
		instanceCmd("mitm [on|off]", "show the instance's outbound HTTP requests at https://mitm.metabase.localhost (restarts the instance)",
			cobra.MaximumNArgs(1), func(iid string, a []string) { mitmCmd(iid, arg(a, 0)) }),
		instanceCmd("env", "print the env vars the instance (would) start with, uncensored: env (mbp env) <cmd>",
			cobra.NoArgs, func(iid string, _ []string) { fmt.Print(envLines(instanceEnv(iid))) }),
		instanceCmd("sql <statement>", "run one statement on the instance's app DB, tab-separated rows on stdout",
			cobra.MinimumNArgs(1), sqlCmd),
		instanceCmd("export [path]", "serialization export", cobra.MaximumNArgs(1),
			func(iid string, a []string) { doExport(iid, arg(a, 0)) }),
		instanceCmd("import [path]", "serialization import", cobra.MaximumNArgs(1),
			func(iid string, a []string) { doImport(iid, or(arg(a, 0), ".")) }),
		execCmd(), sdkCmd(), upgradeCmd(), restoreCmd(), backupsCmd(), tracesCmd(), loginCmd(),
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
	var jar string
	c := instanceCmd("exec [args...]", "run `java -jar <jar> <args>` with the instance's DB env, e.g. mbp exec migrate print",
		cobra.ArbitraryArgs, func(iid string, a []string) {
			if jar != "" {
				jar = filepath.Join(HOME, "jars/"+downloadJar(jar)+".jar")
			}
			execJar(iid, jar, a)
		})
	c.Flags().SetInterspersed(false) // mbp's own flags come first; from the first arg on, all is the jar's
	c.Flags().StringVar(&jar, "jar", "", "run the jar of this version instead (downloaded if missing)")
	return c
}

func upgradeCmd() *cobra.Command {
	var dryRun, yes bool
	c := instanceCmd("upgrade <version>", "change an instance's version (up or down), showing the migrations first",
		cobra.ExactArgs(1), func(iid string, a []string) {
			upgradeInstance(iid, resolveVersion(inEdition(a[0], editionOf(instanceVersion(iid)))), dryRun, yes)
		})
	c.Long = c.Short + ".\n\nThe target jar's own Liquibase lists what it will run at start and which changelog rows it " +
		"does not know. A downgrade runs the current jar's `migrate down` until it knows them all. The app DB is " +
		"copied to metabase_<name>__<old version>__<time> first."
	c.Flags().BoolVar(&dryRun, "dry-run", false, "show the plan, change nothing")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

func restoreCmd() *cobra.Command {
	var yes bool
	// any name: the backups of a removed instance outlive it
	c := anyInstanceCmd("restore [version]", "undo an upgrade: put back the app DB copy it made, and the version it was on",
		cobra.MaximumNArgs(1), func(iid string, a []string) { restoreInstance(iid, arg(a, 0), yes) })
	c.Long = c.Short + ".\n\nTakes the newest copy, or the newest one of [version] (a name from `mbp backups` " +
		"works too).\nThe current app DB is dropped and the copy takes its place, so running it again goes one upgrade further back."
	c.ValidArgsFunction = func(cc *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(a) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return completeBackups(must1(cc.Flags().GetString("name")), func(b Backup) string { return b.Version }, nil)
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return c
}

func loginCmd() *cobra.Command {
	var url string
	c := anyInstanceCmd("login [email]", "open a JWT login for an instance, as admin@example.com unless told otherwise",
		cobra.MaximumNArgs(1), func(iid string, a []string) {
			email := or(arg(a, 0), "admin@example.com")
			if !strings.Contains(email, "@") {
				fail("%q is not an email; the instance is a flag: -n <name>", email)
			}
			if url == "" && !instanceExists(iid) {
				fail("no instance %s; to create it: mbp start -n %s", iid, iid)
			}
			login(or(url, instanceURL(iid)), email)
		})
	c.Flags().StringVar(&url, "url", "", "log in to the Metabase at this URL instead")
	c.MarkFlagsMutuallyExclusive("name", "url")
	return c
}

func backupsCmd() *cobra.Command {
	var iid string
	c := cmd("backups", "list the app DB copies upgrade made, newest first; `backups rm` deletes them",
		cobra.NoArgs, func([]string) {
			cliOut(backupsOf(iid), func(b Backup) []string {
				return []string{b.Name, b.Version, b.Time.Format("2006-01-02 15:04:05"), fmt.Sprintf("%d MB", b.SizeMB), b.DB}
			})
		})
	nameFlag(c, &iid, "", "only the backups of this instance")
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
	c := instanceCmd("sdk [stop]", "an embedding SDK example app (detached) at https://sdk-<name>.metabase.localhost",
		cobra.MaximumNArgs(1), func(iid string, a []string) {
			switch arg(a, 0) {
			case "stop":
				sdkStop(iid)
			case "":
				sdkStart(iid, version, true)
			default:
				fail("usage: mbp sdk [stop] [-n <name>]")
			}
		})
	c.Long = c.Short + ".\n\nMBP_SDK_PLAYGROUND=<dir> uses your own playground (symlinked, hot-reloads) " +
		"instead of the one in mbp: a Vite app with its SSO server in src/server/server.ts."
	c.Flags().StringVar(&version, "sdk-version", "", "SDK version to use instead of the instance's major")
	return c
}

func downloadCmd() *cobra.Command {
	var oss bool
	c := cmd("download <version>", "download a jar, e.g. v1.65.8, or 65 for the latest patch",
		cobra.ExactArgs(1), func(a []string) {
			downloadJar(inEdition(a[0], map[bool]string{true: "oss", false: "ee"}[oss]))
		})
	c.Flags().BoolVar(&oss, "oss", false, "download the OSS jar (v0.*) instead of EE")
	return c
}

// jarCmd prints how to run a jar outside any instance, one arg per line so `(mbp jar 67)` in fish (or
// `$(mbp jar 67)` in sh) splices it into a command: `env (mbp env) (mbp jar 67) migrate print`.
func jarCmd() *cobra.Command {
	var path bool
	c := cmd("jar <version>", "print the java command line that runs a jar (downloaded if missing), --path for the jar alone",
		cobra.ExactArgs(1), func(a []string) {
			j := filepath.Join(HOME, "jars/"+downloadJar(a[0])+".jar")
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
	)
	return c
}

func tokenCmd() *cobra.Command {
	var iid string
	c := cmd("token <token>", "save the premium token that EE instances start with (applied on next start)", cobra.ExactArgs(1),
		func(a []string) { savePremiumToken(a[0], iid) })
	nameFlag(c, &iid, "", "only for this instance; its token wins over the one for all")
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
	cliOut(instancesList(), func(i Instance) []string { return []string{i.Name, i.Version, instanceState(i)} })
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
		fail("usage: mbp profile [on|off] [-n <name>]")
	}
}

func mitmCmd(iid, onOff string) {
	switch onOff {
	case "on", "off":
		setMitm(iid, onOff == "on")
	case "":
		fmt.Println(map[bool]string{true: "on — " + mitmURL(iid), false: "off"}[mitmOn(iid)])
	default:
		fail("usage: mbp mitm [on|off] [-n <name>]")
	}
}

func pgStatus() {
	if pgRunning() {
		fmt.Printf("running on localhost:%d\n", PG_PORT)
	} else {
		fmt.Println("stopped")
	}
}

func sqlCmd(iid string, args []string) {
	pgEnsure()
	for _, row := range pgQuery(strings.Join(args, " "), instanceDBName(iid)) {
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

// selftestNames checks which names are allowed, that two instances never share a port, and what a version prefix means.
func selftestNames() {
	for _, id := range []string{"default", "66", "66-2", "ticket-65340", "sdk"} {
		if !validName(id) {
			fail("valid_name refused %q", id)
		}
	}
	for _, id := range []string{"", "-a", "a-", "a--b", "A", "a.b", "a_b", "../x", "jwt", "mitm", "ui", "sdk-66", "api-66", strings.Repeat("a", maxName+1)} {
		if validName(id) {
			fail("valid_name took %q", id)
		}
	}
	if n := len(backupName(instanceDBName(strings.Repeat("a", maxName)), "v1.66.10.16-beta", time.Now())); n > 63 {
		fail("a backup name can have %d bytes", n)
	}
	vs := []string{"v1.65.8", "v1.65.10", "v1.66.2", "v1.66.2.2", "v1.67.0-beta"}
	for prefix, want := range map[string]string{"": "v1.66.2.2", "65": "v1.65.10", "66.2": "v1.66.2.2", "67": "v1.67.0-beta", "68": ""} {
		if got := newestMatch(vs, prefix); got != want {
			fail("newest_match(%q) = %q, want %q", prefix, got, want)
		}
	}
	if a, b, c := inEdition("66", "oss"), inEdition("v1.66", "oss"), inEdition("66", "ee"); a != "v0.66" || b != "v1.66" || c != "v1.66" {
		fail("in_edition: %s %s %s", a, b, c)
	}
	home := HOME
	defer func() { HOME = home }()
	HOME = must1(os.MkdirTemp("", "mbp-names"))
	defer os.RemoveAll(HOME)
	mkdirAll(instanceDir("old"))
	writeFile(filepath.Join(instanceDir("old"), "version"), "v1.66.2\n")
	if instanceMajor("old") != 66 {
		fail("instance_major comes from the name")
	}
	n := 0
	for instancePort(strconv.Itoa(n)) != instancePort("old") {
		n++
	}
	if catch(func() { pinVersion(strconv.Itoa(n), "v1.66.2") }) == nil || instanceExists(strconv.Itoa(n)) {
		fail("two instances got one port")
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
