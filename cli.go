package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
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

var rootLong = `Deploy, manage, and inspect Metabase instances on your machine, without Docker.

Commands work on the instance called "default". To work on another one, add -n NAME,
or set MBP_INSTANCE. mbp start creates the instance if it doesn't exist.

Each instance has its own address, https://NAME.` + DOMAIN + `, version, application
database, and Git repo for remote sync. The dashboard is at https://` + DOMAIN + `.

A version is a major version (66), the start of one (66.2), an exact release (v1.66.2),
latest (the newest release), or lts (the newest release with long-term support).
latest and lts are always Metabase Enterprise. For Metabase OSS, use latest-oss or lts-oss.
v1 is Metabase Enterprise, which needs a token (mbp token) for its paid features. v0 is Metabase OSS.

mbp downloads what it needs: Java %s or newer, Caddy, Mailpit, Jaeger, and Node.js if they
aren't on your PATH, and always its own PostgreSQL and mitmproxy. For ports, paths, and
the variables that change them, run mbp status.

Files: %s`

const rootExample = `  mbp token YOUR_TOKEN     # once, for Enterprise versions
  mbp start latest         # create and start "default", on the latest release
  mbp login                # open it in the browser, logged in as an admin
  mbp start 65 -n old      # a second instance, on Metabase 65
  mbp down                 # stop everything; your data stays`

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
	if b, ok := parseBackup("mbp_backup_x7", `{"instance":"ticket-65340","version":"v1.66.0.6-beta","time":"2026-12-24T14:30:00-03:00"}`); !ok ||
		b.ID != "x7" || b.Name != "ticket-65340" || b.Version != "v1.66.0.6-beta" || b.Time.Unix() != 1798133400 {
		fail("parse_backup = %+v", b)
	}
	for _, comment := range []string{"", "a note", "{}"} { // listed, but no instance's
		if b, ok := parseBackup("mbp_backup_x7", comment); !ok || b.ID != "x7" || b.Name != "" {
			fail("parse_backup with the comment %q = %+v, %v", comment, b, ok)
		}
	}
	for _, db := range []string{"postgres", instanceDBName("66"), instanceDBName("mbp-backup-x7")} {
		if _, ok := parseBackup(db, ""); ok {
			fail("parse_backup took %s for a backup", db)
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
	selftestExamples()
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
	selftestChildEnv()
	selftestPR()
	for in, want := range map[string]string{"-Xmx2g": "-Xmx2g", "a|b*": "'a|b*'", "it's": `'it'\''s'`, "": "''"} {
		if got := shellQuote(in); got != want {
			fail("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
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

// doc adds what a command's one-line description leaves out. Each example is checked by selftestExamples.
func doc(c *cobra.Command, long, example string) *cobra.Command {
	if long != "" {
		c.Long = c.Short + ".\n\n" + long
	}
	c.Example = example
	return c
}

// completeArg completes the args from what the command's Use says they are.
func completeArg(c *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
	var out []string
	switch use := arg(strings.Fields(c.Use), len(a)+1); use {
	case "[on|off]", "[stop]":
		out = strings.Split(strings.Trim(use, "[]"), "|")
	case "[path]":
		return nil, cobra.ShellCompDirectiveDefault // the shell's own file completion
	case "<version>":
		out = append(out, "latest", "lts", "latest-oss", "lts-oss")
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
	nameFlag(c, &iid, env("MBP_INSTANCE", "default"), "instance to use; MBP_INSTANCE changes the default")
	return c
}

// instanceCmd is an anyInstanceCmd that needs the instance to exist. The check belongs here rather than in each command's
// body, because an unknown name that reaches instanceEnv() and gitRepo() gets state created for it.
func instanceCmd(use, short string, args cobra.PositionalArgs, run func(iid string, args []string)) *cobra.Command {
	return anyInstanceCmd(use, short, args, func(iid string, a []string) {
		if !instanceExists(iid) {
			fail("no instance %s; to create it: mbp start <version> -n %s", iid, iid)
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
	c.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return c
}

// editionFlags adds --oss and --ee to c, and returns what reads them: "oss", "ee", or "" for neither.
func editionFlags(c *cobra.Command, oss, ee string) func() string {
	var isOSS, isEE bool
	c.Flags().BoolVar(&isOSS, "oss", false, oss)
	c.Flags().BoolVar(&isEE, "ee", false, ee)
	c.MarkFlagsMutuallyExclusive("oss", "ee")
	return func() string {
		switch {
		case isOSS:
			return "oss"
		case isEE:
			return "ee"
		}
		return ""
	}
}

// startCmd is `mbp start`. A PR's URL also names the instance, unless -n or MBP_INSTANCE does.
func startCmd() *cobra.Command {
	var c *cobra.Command
	var edition func() string
	var env *[]string
	c = anyInstanceCmd("start <version>", "Start an instance, or create it", cobra.ExactArgs(1), func(iid string, a []string) {
		want, changes := a[0], parseEnvFlags(*env)
		if strings.Contains(want, "://") {
			name, version := resolvePR(want, or(edition(), "ee"))
			if want = version; !c.Flags().Changed("name") && os.Getenv("MBP_INSTANCE") == "" {
				iid = name
			}
			if !instanceExists(iid) {
				downloadJar(version) // before the instance exists: CI may have no jar
			}
		}
		startVersion(iid, withEdition(want, edition()), changes)
	})
	env = envFlag(c)
	edition = editionFlags(c, "run Metabase OSS", "run Metabase Enterprise (the default)")
	return c
}

// startVersion starts the instance, after creating it when it does not exist.
func startVersion(iid, want string, envChanges map[string]string) {
	cur := instanceVersion(iid)
	if cur != "" && versionAliasRE.MatchString(want) {
		want = resolveVersion(want)
	}
	if cur == "" || want == "" { // resolveVersion refuses ""
		pinVersion(iid, resolveVersion(want))
	} else if !matchesVersion(cur, want) { // a different version means migrations: that is upgrade's job
		fail("%s is on %s; to start it as it is: mbp restart -n %s; to change it: mbp upgrade %s -n %s; for another instance: mbp start %s -n <new name>",
			iid, cur, iid, want, iid, want)
	}
	saveUserEnv(iid, envChanges)
	if len(envChanges) > 0 && instancePID(iid) != 0 {
		warnf("metabase-%s is running; to apply the environment variables: mbp restart -n %s", iid, iid)
	}
	startInstance(iid, false)
}

func rootCmd() *cobra.Command {
	cobra.EnableCommandSorting = false // the order below: the most used first
	root := &cobra.Command{Use: "mbp", Short: "Deploy, manage, and inspect Metabase instances on your machine",
		Long: fmt.Sprintf(rootLong, TOOL_VERSIONS["java"], HOME), Example: rootExample,
		SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().BoolVar(&cliJSON, "json", false, "print lists as JSON")
	root.PersistentFlags().StringVarP(&cliFormat, "format", "f", "", "print each row of a list with this Go template, like '{{.Version}}'; --json shows the fields")
	root.MarkFlagsMutuallyExclusive("json", "format")
	root.PersistentPreRun = func(*cobra.Command, []string) { mkdirAll(HOME) }

	add := func(id, title string, cs ...*cobra.Command) {
		root.AddGroup(&cobra.Group{ID: id, Title: title})
		for _, c := range cs {
			c.GroupID = id
			root.AddCommand(c)
		}
	}

	add("inst", "Run instances:",
		doc(startCmd(),
			"Returns when Metabase is ready. The version of an existing instance must match. To start one without naming its\n"+
				"version, use mbp restart. To change its version, use mbp upgrade.\n\n"+
				"The version can also be the URL of a Metabase pull request. mbp then runs the JAR that CI built for its newest\n"+
				"commit, on an instance called pr-NUMBER (pr-NUMBER-oss with --oss) unless -n or MBP_INSTANCE names it. This needs a\n"+
				"GitHub login: a token in GH_TOKEN or GITHUB_TOKEN, or else the one that git has for https://github.com.\n\n"+
				"Metabase does not get the environment variables of your shell. To set one, use -e.\n\n"+
				"A name can have up to "+strconv.Itoa(maxName)+" lowercase letters, numbers, and hyphens.",
			"  mbp start latest             # the latest release\n  mbp start lts -n lts         # the latest long-term support release\n  mbp start 65 -n old          # the latest 65\n"+
				"  mbp start v1.66.2 -n repro   # an exact release\n  mbp start latest-oss -n oss  # Metabase OSS, no token needed\n"+
				"  mbp start https://github.com/metabase/metabase/pull/12345\n"+
				"  mbp start 66 -e MB_JDBC_DATA_WAREHOUSE_MAX_CONNECTION_POOL_SIZE=1"),
		instanceCmd("stop", "Stop an instance and its SDK app", cobra.NoArgs,
			func(iid string, _ []string) { stopInstance(iid) }),
		restartCmd(),
		loginCmd(),
		doc(cmd("ls", "List your instances", cobra.NoArgs, listInstances), "",
			"  mbp ls\n  mbp ls --json\n  mbp ls -f {{.URL}}"),
		upgradeCmd(), restoreCmd(), backupsCmd(),
		doc(instanceCmd("pin <version>", "Set the version for the next start, without a backup", cobra.ExactArgs(1),
			func(iid string, a []string) {
				pinVersion(iid, resolveVersion(inEdition(a[0], editionOf(instanceVersion(iid)))))
			}), "Metabase migrates the application database when it starts on a newer version, and may refuse to start on an\n"+
			"older one. mbp upgrade shows the migrations first, and makes a backup.", ""),
		destroyCmd("reset", "Delete the application database of an instance, and start fresh", "its app DB",
			func(iid string) { resetInstance(iid, false) }),
		doc(destroyCmd("rm", "Delete an instance: its database, config, logs, and Git repo", "its app DB, config, logs and git repo", removeInstance),
			"Its backups stay. To delete those too, use mbp backups rm.", "  mbp rm -n old"),
	)
	add("test", "Inspect and test:",
		doc(instanceCmd("sql <statement>", "Run a SQL statement on the application database",
			cobra.MinimumNArgs(1), sqlCmd), "Prints the rows with tabs between the columns.",
			"  mbp sql \"SELECT email FROM core_user\""),
		doc(instanceCmd("mitm [on|off]", "Capture the HTTP requests that Metabase makes",
			cobra.MaximumNArgs(1), func(iid string, a []string) { mitmCmd(iid, arg(a, 0)) }),
			"See them, with their headers and bodies, at https://mitm."+DOMAIN+". Turning it on or off restarts the\n"+
				"instance if it's running. Without on or off, shows whether it's on.",
			"  mbp mitm on\n  mbp mitm off"),
		doc(instanceCmd("profile [on|off]", "Trace API requests, background jobs, and their SQL",
			cobra.MaximumNArgs(1), func(iid string, a []string) { profileCmd(iid, arg(a, 0)) }),
			"See the traces at https://"+DOMAIN+"/traces, or in Jaeger at https://jaeger."+DOMAIN+". Turning tracing on or\n"+
				"off restarts the instance if it's running. Without on or off, shows whether it's on.",
			"  mbp profile on\n  mbp profile off"),
		tracesCmd(), sdkCmd(),
		doc(instanceCmd("export [path]", "Export content to a folder, with serialization", cobra.MaximumNArgs(1),
			func(iid string, a []string) { doExport(iid, arg(a, 0)) }),
			"The instance must be running. Without a path, creates mbexport-NAME-TIME in the current folder.",
			"  mbp export ./content -n old\n  mbp import ./content"),
		doc(instanceCmd("import [path]", "Import content from a folder, with serialization", cobra.MaximumNArgs(1),
			func(iid string, a []string) { doImport(iid, or(arg(a, 0), ".")) }),
			"The instance must be running. Without a path, imports the current folder.",
			"  mbp export ./content -n old\n  mbp import ./content"),
		doc(instanceCmd("env", "Print the environment variables of an instance, including its secrets",
			cobra.NoArgs, func(iid string, _ []string) { fmt.Print(envLines(instanceEnv(iid))) }),
			"One NAME=value per line, to run another program with them.",
			"  env (mbp env) COMMAND      # fish\n  env $(mbp env) COMMAND     # bash, zsh"),
		execCmd(),
		featuresCmd(),
	)
	add("jars", "Metabase versions:", versionsCmd(), downloadCmd(), jarCmd())
	add("infra", "Manage mbp:",
		tokenCmd(), uiCmd(),
		cmd("status", "Show the services, the downloaded JARs, and every setting", cobra.NoArgs, doStatus),
		cmd("down", "Stop every instance and service", cobra.NoArgs, func([]string) { downAll() }),
		pgCmd(),
		cmd("tools", "Show where Java, Caddy, and the other programs are, and download the missing ones", cobra.NoArgs, listTools),
		doc(cmd("serve", "Run the dashboard in the foreground", cobra.NoArgs, func([]string) { serve() }),
			"mbp start and mbp ui already run it in the background.", ""),
		cmd("selftest", "Run mbp's own checks", cobra.NoArgs, func([]string) { selftest() }),
	)
	root.SetHelpCommandGroupID("infra")
	root.SetCompletionCommandGroupID("infra")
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
	c := cmd("ui", "Start the dashboard, and print a link that logs you in", cobra.NoArgs, func([]string) {
		ensureCaddy()
		url := uiLoginURL()
		if open {
			openURL(url)
		}
		fmt.Println(url)
	})
	c.Flags().BoolVar(&open, "open", false, "also open the link in your browser")
	doc(c, "The link works once, for one minute.", "  mbp ui --open")
	return c
}

func execCmd() *cobra.Command {
	var jar string
	c := instanceCmd("exec [args...]", "Run a Metabase command against the application database",
		cobra.ArbitraryArgs, func(iid string, a []string) {
			if jar != "" {
				jar = filepath.Join(HOME, "jars/"+downloadJar(jar)+".jar")
			}
			execJar(iid, jar, a)
		})
	c.Flags().SetInterspersed(false) // mbp's own flags come first; from the first arg on, all is the jar's
	c.Flags().StringVar(&jar, "jar", "", "use the JAR of this version instead of the instance's")
	doc(c, "Runs java -jar metabase.jar with the environment of the instance. Put -n and --jar before the Metabase command.",
		"  mbp exec migrate print\n  mbp exec -n old --jar 66 migrate print")
	return c
}

func upgradeCmd() *cobra.Command {
	var dryRun, yes bool
	c := instanceCmd("upgrade <version>", "Upgrade or downgrade an instance",
		cobra.ExactArgs(1), func(iid string, a []string) {
			upgradeInstance(iid, resolveVersion(inEdition(a[0], editionOf(instanceVersion(iid)))), dryRun, yes)
		})
	doc(c, "Shows the migrations and asks before it changes anything. Then it stops the instance, backs up the application\n"+
		"database, and starts the new version. To go back, use mbp restore.\n\n"+
		"A downgrade can only go to the previous major version that the instance ran.",
		"  mbp upgrade 67 --dry-run     # only show the migrations\n  mbp upgrade 67")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "show the migrations, and change nothing")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return c
}

func restoreCmd() *cobra.Command {
	var yes bool
	// any name: the backups of a removed instance outlive it
	c := anyInstanceCmd("restore [version]", "Undo an upgrade",
		cobra.MaximumNArgs(1), func(iid string, a []string) { restoreInstance(iid, arg(a, 0), yes) })
	doc(c, "Replaces the application database with the newest backup, and starts the version that made it. You lose every\n"+
		"change made after the backup. Run it again to go back one more upgrade.\n\n"+
		"To choose another backup, add its version, or its ID from mbp backups. This also works after mbp rm.",
		"  mbp restore\n  mbp restore v1.65.8")
	c.ValidArgsFunction = func(cc *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(a) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return completeBackups(must1(cc.Flags().GetString("name")), func(b Backup) string { return b.Version }, nil)
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return c
}

func loginCmd() *cobra.Command {
	var url string
	c := anyInstanceCmd("login [email]", "Open an instance in the browser, logged in",
		cobra.MaximumNArgs(1), func(iid string, a []string) {
			email := or(arg(a, 0), "admin@example.com")
			if !strings.Contains(email, "@") {
				fail("%q is not an email; the instance is a flag: -n <name>", email)
			}
			if url == "" && !instanceExists(iid) {
				fail("no instance %s; to create it: mbp start <version> -n %s", iid, iid)
			}
			if url == "" {
				requireSSO(iid)
			}
			login(or(url, instanceURL(iid)), email)
		})
	c.Flags().StringVar(&url, "url", "", "log in to the Metabase at this address instead")
	doc(c, "Logs in with JWT SSO as admin@example.com, unless you name another account, like alice@example.com or\n"+
		"bob@example.com. Metabase OSS doesn't have JWT SSO.",
		"  mbp login\n  mbp login alice@example.com -n old")
	c.MarkFlagsMutuallyExclusive("name", "url")
	return c
}

func backupsCmd() *cobra.Command {
	var iid string
	c := cmd("backups", "List the backups that mbp upgrade made",
		cobra.NoArgs, func([]string) {
			cliOut(backupsOf(iid), func(b Backup) []string {
				if b.Name == "" {
					return []string{b.ID, "unknown (mbp stopped while it made this backup)", "", "", fmt.Sprintf("%d MB", b.SizeMB)}
				}
				return []string{b.ID, b.Name, b.Version, b.Time.Local().Format("2006-01-02 15:04:05"), fmt.Sprintf("%d MB", b.SizeMB)}
			})
		})
	nameFlag(c, &iid, "", "only the backups of this instance (default all)")
	rm := cmd("rm <id>...", "Delete backups, by the ID in the first column of mbp backups", cobra.MinimumNArgs(1), removeBackups)
	rm.ValidArgsFunction = func(_ *cobra.Command, a []string, _ string) ([]string, cobra.ShellCompDirective) {
		return completeBackups("", func(b Backup) string { return b.ID }, a)
	}
	c.AddCommand(rm)
	return c
}

func tracesCmd() *cobra.Command {
	var yes bool
	purge := cmd("purge", "Delete the traces of every instance, and restart Jaeger", cobra.NoArgs, func([]string) {
		if yes || confirm("Delete the traces of all instances? This cannot be undone.") {
			jaegerPurge()
		}
	})
	purge.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	c := &cobra.Command{Use: "traces", Short: "Manage the traces that mbp profile makes", Long: "Manage the traces that mbp profile makes. To see them, go to https://" + DOMAIN + "/traces."}
	c.AddCommand(purge)
	return c
}

func sdkCmd() *cobra.Command {
	var version string
	c := instanceCmd("sdk [stop]", "Run an example app that embeds the instance with the SDK",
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
	doc(c, "The app runs in the background at https://sdk-NAME."+DOMAIN+". To use your own app, set MBP_SDK_PLAYGROUND to its\n"+
		"folder. It must be a Vite app, with its SSO server in src/server/server.ts.",
		"  mbp sdk\n  mbp sdk stop\n  MBP_SDK_PLAYGROUND=~/my-app mbp sdk")
	c.Flags().StringVar(&version, "sdk-version", "", "version of the SDK; the default matches the Metabase version")
	return c
}

func downloadCmd() *cobra.Command {
	var edition func() string
	c := cmd("download <version>", "Download a JAR without starting it",
		cobra.ExactArgs(1), func(a []string) {
			downloadJar(withEdition(a[0], edition()))
		})
	edition = editionFlags(c, "download Metabase OSS", "download Metabase Enterprise (the default)")
	doc(c, "", "  mbp download 65\n  mbp download v1.66.2\n  mbp download 66 --oss")
	return c
}

// jarCmd prints how to run a jar outside any instance, one arg per line so `(mbp jar 67)` in fish (or
// `$(mbp jar 67)` in sh) splices it into a command: `env (mbp env) (mbp jar 67) migrate print`.
func jarCmd() *cobra.Command {
	var path bool
	c := cmd("jar <version>", "Print the command that runs a JAR, and download the JAR if it's missing",
		cobra.ExactArgs(1), func(a []string) {
			j := filepath.Join(HOME, "jars/"+downloadJar(a[0])+".jar")
			argv := append([]string{tool("java", "")}, "-jar", j)
			if path {
				argv = []string{j}
			}
			fmt.Println(strings.Join(argv, "\n"))
		})
	c.ValidArgsFunction = completeArg
	c.Flags().BoolVar(&path, "path", false, "print only the path of the JAR")
	doc(c, "Prints one argument per line, so that a shell can use the output in another command.",
		"  mbp jar 66 --path")
	return c
}

func pgCmd() *cobra.Command {
	c := cmd("pg", "Manage the PostgreSQL server at localhost:"+strconv.Itoa(PG_PORT), cobra.NoArgs, nil)
	c.Run = func(*cobra.Command, []string) { pgStatus() }
	psql := cmd("psql [args...]", "Open psql on the server, if you have psql installed", cobra.ArbitraryArgs,
		func(a []string) { pgEnsure(); psql(a...) })
	psql.DisableFlagParsing = true // the flags are psql's
	c.AddCommand(
		cmd("start", "Start the server", cobra.NoArgs, func([]string) { pgEnsure() }),
		cmd("stop", "Stop the server", cobra.NoArgs, func([]string) { pgStop() }),
		cmd("status", "Show whether the server is running", cobra.NoArgs, func([]string) { pgStatus() }),
		psql,
	)
	return c
}

func tokenCmd() *cobra.Command {
	var iid string
	c := cmd("token <token>", "Save the token for Metabase Enterprise", cobra.ExactArgs(1),
		func(a []string) { savePremiumToken(a[0], iid) })
	nameFlag(c, &iid, "", "save the token for this instance only")
	doc(c, "Metabase reads the token when it starts. mbp uses the token of the instance first, then\nthe token for all instances. Staging tokens don't work.",
		"  mbp token YOUR_TOKEN\n  mbp token YOUR_TOKEN -n old")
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
	var all, latest, asc, long bool
	var edition func() string
	var since, n int
	c := cmd("versions [prefix]", "List the JARs you've downloaded, or every published version", cobra.MaximumNArgs(1),
		func(a []string) {
			prefix := ""
			if len(a) > 0 {
				prefix = a[0]
			}
			listVersions(prefix, all, edition(), latest, since, asc, n, long)
		})
	c.Example = "  mbp versions                 # the JARs you've downloaded\n  mbp versions -a 64           # every published 64\n  mbp versions -a 64.8         # 64.8, 64.8.1, ...\n  mbp versions -a --latest     # the newest release of each major version"
	c.Flags().BoolVarP(&all, "all", "a", false, "every published version, not only downloaded ones")
	c.Flags().BoolVar(&latest, "latest", false, "only the newest non-beta release of each major")
	c.Flags().IntVar(&since, "since", 0, "only majors >= this one, e.g. 54")
	c.Flags().BoolVar(&asc, "asc", false, "oldest first")
	c.Flags().IntVarP(&n, "n", "n", 0, "only the first n rows (after --asc)")
	edition = editionFlags(c, "only OSS (v0)", "only Enterprise (v1)")
	c.Flags().BoolVarP(&long, "long", "l", false, "also show the edition and the size of the JAR")
	return c
}

func featuresCmd() *cobra.Command {
	c := cmd("features", "List Metabase's premium feature flags, from the store", cobra.NoArgs,
		func([]string) {
			var body struct {
				All []string `json:"all_features"`
			}
			httpJSON("https://store-api.metabase.com/api/v2/token-features", &body)
			slices.Sort(body.All)
			cliOut(body.All, func(f string) []string { return []string{f} })
		})
	c.Example = "  mbp features\n  mbp features --json\n  mbp features -f {{.}}"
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
			latest && (strings.Contains(v, "beta") || commitBuildRE.MatchString(v) || seen[fmt.Sprint(k[:2])]) {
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
	root := rootCmd()
	runPlugin(root, os.Args[1:]) // git-style: an unknown command runs mbp-<word> from the PATH
	if err := catch(func() { must(root.Execute()) }); err != nil {
		fmt.Fprintf(os.Stderr, "\033[31merror:\033[0m %s\n", err)
		os.Exit(1)
	}
}

// runPlugin is git-style extension: when the first word is not a built-in command, mbp runs the executable
// mbp-<word> on the PATH, with the rest of the arguments, so `mbp foo` runs `mbp-foo`. It returns, and mbp handles
// the word itself (usually as cobra's "unknown command"), when there is no such executable. mbp ships no plugin of
// its own; this only lets one live beside it on the PATH.
func runPlugin(root *cobra.Command, args []string) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return
	}
	if c, _, _ := root.Find(args); c != root {
		return // a built-in command, or one of its subcommands
	}
	if path, err := exec.LookPath("mbp-" + args[0]); err == nil {
		execReplace(append([]string{path}, args[1:]...), os.Environ())
	}
}

// selftestExamples checks that every example in the help is a command line that mbp accepts.
func selftestExamples() {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, line := range strings.Split(c.Example, "\n") {
			line, _, _ = strings.Cut(line, "#")
			words := strings.Fields(line)
			if len(words) == 0 || words[0] != "mbp" {
				continue
			}
			found, rest, err := rootCmd().Find(words[1:]) // a new tree each time: flags keep their values
			if err == nil {
				err = found.ParseFlags(rest)
			}
			if err == nil {
				err = found.ValidateArgs(found.Flags().Args())
			}
			if err != nil {
				fail("example %q of %q: %v", line, c.CommandPath(), err)
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd())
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
	if long := strings.Repeat("a", maxName); !validName(long) || len(instanceDBName(long)) > 63 || len("sdk-api-"+long) > 63 {
		fail("the longest name does not fit a database name or a hostname")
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
	for what, want := range map[string]string{"latest": "v1", "lts": "v1.64", "latest-oss": "v0", "lts-oss": "v0.64", "66": "66", "v1.66": "v1.66"} {
		if got := expandAlias(what, func() int { return 64 }); got != want {
			fail("expand_alias(%q) = %q, want %q", what, got, want)
		}
	}
	if got := newestLTS([]majorSupport{{70, "2027-06-01", true}, {66, "2026-12-01", false}, {64, "2026-09-16", true}, {58, "2025-12-17", true}}, "2026-12-23"); got != 64 {
		fail("newest_lts = %d", got)
	}
	if a, b, c := inEdition("lts", "oss"), inEdition("lts-oss", "ee"), inEdition("lts", "ee"); a != "lts" || b != "lts-oss" || c != "lts" {
		fail("in_edition of an alias: %s %s %s", a, b, c)
	}
	for in, want := range map[[2]string]string{{"66", ""}: "66", {"66", "oss"}: "v0.66", {"66", "ee"}: "v1.66", {"latest", "oss"}: "latest-oss",
		{"lts", "ee"}: "lts", {"lts-oss", "oss"}: "lts-oss", {"v1.66.2", "ee"}: "v1.66.2", {"v0", "oss"}: "v0",
		{"v1", "oss"}: "", {"v1.66", "oss"}: "", {"v0.66", "ee"}: "", {"latest-oss", "ee"}: ""} { // "": refused
		got := ""
		if err := catch(func() { got = withEdition(in[0], in[1]) }); (err != nil) != (want == "") || got != want {
			fail("with_edition(%q, %q) = %q (%v), want %q", in[0], in[1], got, err, want)
		}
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
