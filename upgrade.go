package main

import (
	"bufio"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// jarCLJAt evaluates a Clojure script on a jar's classpath; returns what it prints on stdout, with the error (its stderr
// appended when the JVM fails). log4j2-stderr.xml replaces the jar's log4j config so every log line goes to stderr.
func jarCLJAt(jar, expr string, extraEnv map[string]string) (string, error) {
	cmd := exec.Command(tool("java", ""), "-Dlog4j2.configurationFile="+filepath.Join(SCRIPT_DIR, "log4j2-stderr.xml"),
		"-cp", jar, "clojure.main", "-") // the script on stdin: unlike -e, it prints no form's value
	cmd.Stdin = strings.NewReader(expr)
	cmd.Dir = HOME // else an empty H2 app DB lands in the cwd
	cmd.Env = childEnv(extraEnv)
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok {
		out = append(out, ee.Stderr...)
	}
	return string(out), err
}

//go:embed clj/upgrade-plan.clj
var UPGRADE_PLAN_CLJ string

//go:embed clj/down-plan.clj
var DOWN_PLAN_CLJ string

type changeset struct{ Kind, ID, File, Flags, Comment string }

// plan is what the plan scripts print: UPGRADE_PLAN_CLJ fills Changesets, DOWN_PLAN_CLJ also Major.
type plan struct {
	Major      *int
	Changesets []changeset
}

// jarPlan runs a plan script with `jar` against the instance's app DB.
func jarPlan(iid, jar, script string) plan {
	out, err := jarCLJAt(jar, script, instanceEnv(iid))
	var p plan
	if err == nil {
		err = json.Unmarshal([]byte(out), &p)
	}
	if err != nil {
		fail("planning with %s failed: %v\n%s", jar, err, out)
	}
	for i, c := range p.Changesets { // whitespace runs (multi-line comments) to one space, for one line each
		p.Changesets[i].Comment = strings.Join(strings.Fields(c.Comment), " ")
	}
	return p
}

func ofKind(cs []changeset, kind string) []changeset {
	return slices.DeleteFunc(slices.Clone(cs), func(c changeset) bool { return c.Kind != kind })
}

// withComments fills each changeset's comment from its databasechangelog row (the rollback plan has keys only).
func withComments(db string, cs []changeset) []changeset {
	text := map[[2]string]string{}
	for _, r := range pgQuery("SELECT filename, id, coalesce(nullif(comments, ''), description, '') FROM databasechangelog", db) {
		text[[2]string{*r[0], *r[1]}] = *r[2]
	}
	for i := range cs {
		cs[i].Comment = text[[2]string{cs[i].File, cs[i].ID}]
	}
	return cs
}

// printChangesets lists changesets grouped by changelog file, in plan order.
func printChangesets(cs []changeset) {
	file := ""
	for _, c := range cs {
		if c.File != file {
			file = c.File
			fmt.Printf("  %s\n", file)
		}
		flags := ""
		if c.Flags != "" {
			flags = "[" + c.Flags + "] "
		}
		line := []rune(flags + c.Comment)
		if len(line) > 100 { // ponytail: fixed width; --all/full comments if it hides something that matters
			line = append(line[:99], '…')
		}
		fmt.Printf("    %-26s %s\n", c.ID, string(line))
	}
}

func confirm(q string) bool {
	fmt.Printf("%s [y/N] ", q)
	ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(ans), "y")
}

// upgradeInstance moves a release instance to `target`, up or down, after showing what the target jar's Liquibase
// will do to the app DB and asking. Down runs the current jar's `migrate down` once, after showing its plan.
func upgradeInstance(iid, target string, dryRun, yes bool) {
	if !instVersionRE.MatchString(target) {
		fail("bad version %q (expected like v1.65.8 or v1.66.0.6-beta)", target)
	}
	current := instanceVersion(iid)
	if current == target {
		fail("metabase-%s is already on %s", iid, target)
	}
	db := instanceDBName(iid)
	pgEnsure()
	if !pgOne(pgQuery(fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname='%s'", db), "")) {
		logf("metabase-%s has no app database yet: nothing to migrate", iid)
		if !dryRun {
			pinVersion(iid, target)
		}
		return
	}
	down := current != "" && slices.Compare(versionKey(target), versionKey(current)) < 0
	targetJar := filepath.Join(HOME, "jars/"+target+".jar")
	if !exists(targetJar) {
		downloadJar(target)
	}
	var run []changeset
	if down {
		// one JVM: the current jar plans its own `migrate down`, which goes back to the previous recorded major
		logf("Asking %s what its `migrate down` would do to %s...", current, db)
		p := jarPlan(iid, resolveJar(iid), DOWN_PLAN_CLJ)
		if p.Major == nil {
			fail("%s has no earlier Metabase major recorded in databasechangelog_version (it was created on %s, or on a "+
				"version before 64), so `migrate down` has nothing to roll back to", db, current)
		}
		major := *p.Major
		if major != majorOf(target) {
			fail("`migrate down` from %s goes back to major %d, not %d; downgrade to a %d version first", current, major,
				majorOf(target), major)
		}
		fmt.Printf("\nmetabase-%s: %s -> %s (downgrade)\n\n", iid, current, target)
		drop, keep := withComments(db, ofKind(p.Changesets, "drop")), withComments(db, ofKind(p.Changesets, "keep"))
		fmt.Printf("%d changesets will be rolled back by %s's `migrate down` to major %d:\n", len(drop), current, major)
		printChangesets(drop)
		if len(keep) > 0 {
			fmt.Printf("\n%d re-run (runOnChange) changesets predate %d and stay; %s re-runs them at start:\n", len(keep), major, target)
			printChangesets(keep)
		}
	} else {
		logf("Asking %s's Liquibase about %s...", target, db)
		p := jarPlan(iid, targetJar, UPGRADE_PLAN_CLJ)
		var stays []changeset
		run, stays = ofKind(p.Changesets, "run"), ofKind(p.Changesets, "unknown")
		fmt.Printf("\nmetabase-%s: %s -> %s (upgrade)\n\n", iid, current, target)
		fmt.Printf("%d changesets will run when %s starts:\n", len(run), target)
		printChangesets(run)
		if len(stays) > 0 {
			fmt.Printf("\n%d changelog rows are unknown to %s (bookkeeping, or removed upstream); they stay:\n", len(stays), target)
			printChangesets(stays)
		}
	}
	if dryRun {
		return
	}
	wasRunning := instancePID(iid) != 0
	fmt.Println()
	if wasRunning {
		fmt.Printf("metabase-%s is running; it will be stopped.\n", iid)
	}
	backup := newBackupDB()
	fmt.Printf("Backup: %s -> %s\n", db, backup)
	if !yes && !confirm("Continue?") {
		fail("aborted")
	}

	stopInstance(iid)
	logf("Backing up %s to %s", db, backup)
	makeBackup(iid, current, backup)
	restore := "to go back: mbp restore -n " + iid

	if down {
		logLine := filepath.Join(instanceDir(iid), "migrate-down.log")
		logf("%s: migrate down (log: %s)", current, logLine)
		if err := migrateDown(iid, resolveJar(iid), logLine); err != nil {
			fail("migrate down failed: %v (see %s)\n%s", err, logLine, restore)
		}
	}
	pinVersion(iid, target)
	logf("Starting metabase-%s on %s; %s", iid, target, restore)
	startInstance(iid, false)
}

// migrateDown runs `<jar> migrate down` in the foreground with the instance's DB env, appending output to `logfile`.
func migrateDown(iid, jar, logfile string) error {
	f := must1(os.OpenFile(logfile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644))
	defer f.Close()
	argv := append(append([]string{}, JAVA_OPTS...), "-jar", jar)
	c := exec.Command(tool("java", ""), append(argv, "migrate", "down")...)
	c.Dir, c.Stdout, c.Stderr, c.Env = instanceDir(iid), f, f, childEnv(instanceEnv(iid))
	return c.Run()
}

// --- restore -------------------------------------------------------------------

// backupPrefix starts the database name of every backup; no app DB has it (instanceDBName).
const backupPrefix = "mbp_backup_"

// Backup is a copy of an app DB that upgradeInstance made. The database's comment records what it is, as JSON: Postgres
// keeps it through a rename and drops it with the database, so no list can disagree with what is there.
type Backup struct {
	ID      string    // the database is mbp_backup_<ID>
	Name    string    // the instance, which may be removed by now; "" when mbp died before it wrote the comment
	Version string    // what the instance ran when the copy was made
	Time    time.Time // when it was made
	SizeMB  int
	DB      string
}

type backupComment struct {
	Instance string    `json:"instance"`
	Version  string    `json:"version"`
	Time     time.Time `json:"time"`
}

// makeBackup copies the app DB of a stopped instance to the database db.
func makeBackup(iid, version, db string) {
	comment := string(must1(json.Marshal(backupComment{iid, version, time.Now().Truncate(time.Second)})))
	pgQuery(fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE "%s"`, db, instanceDBName(iid)), "") // not allowed in a transaction
	pgQuery(fmt.Sprintf(`COMMENT ON DATABASE "%s" IS '%s'`, db, strings.ReplaceAll(comment, "'", "''")), "")
}

func newBackupDB() string { return backupPrefix + strings.ToLower(rand.Text()[:8]) }

// parseBackup reads a database's name and comment; ok is false for a database that is not a backup.
func parseBackup(db, comment string) (b Backup, ok bool) {
	id, ok := strings.CutPrefix(db, backupPrefix)
	var c backupComment
	if !ok || json.Unmarshal([]byte(comment), &c) != nil || !instVersionRE.MatchString(c.Version) {
		return Backup{ID: id, DB: db}, ok // still listed, so that it can be deleted
	}
	return Backup{ID: id, Name: c.Instance, Version: c.Version, Time: c.Time, DB: db}, ok
}

// backupsOf lists the instance's backups ("" for every instance's, and those without a comment), newest first.
func backupsOf(iid string) []Backup {
	pgEnsure()
	out := []Backup{}
	for _, r := range pgQuery("SELECT datname, coalesce(shobj_description(oid, 'pg_database'), ''), pg_database_size(oid) / 1048576 FROM pg_database", "") {
		if b, ok := parseBackup(*r[0], *r[1]); ok && (iid == "" || b.Name == iid) {
			b.SizeMB, _ = strconv.Atoi(*r[2])
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b Backup) int { return b.Time.Compare(a.Time) })
	return out
}

// removeBackups drops backups by ID; it checks them all first, so a typo drops nothing.
func removeBackups(ids []string) {
	bs := backupsOf("")
	for _, id := range ids {
		if !slices.ContainsFunc(bs, func(b Backup) bool { return b.ID == id }) {
			fail("%s is not a backup (see: mbp backups)", id)
		}
	}
	for _, id := range ids {
		logf("Dropping backup %s", id)
		pgQuery(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s"`, backupPrefix+id), "")
	}
}

// restoreInstance undoes an upgrade: the newest backup (of `which`, a version or a backup's ID, when
// given) becomes the app DB again, on the version it was made on. The backup is renamed, not copied, so
// repeated restores walk back through repeated upgrades.
func restoreInstance(iid, which string, yes bool) {
	bs := backupsOf(iid)
	i := slices.IndexFunc(bs, func(b Backup) bool { return which == "" || which == b.Version || which == b.ID })
	if i < 0 {
		fail("metabase-%s has no backup %s(see: mbp backups -n %s)", iid, strings.TrimLeft(which+" ", " "), iid)
	}
	b, db := bs[i], instanceDBName(iid)
	fmt.Printf("metabase-%s: %s -> %s, app DB as of %s\n", iid, or(instanceVersion(iid), "(removed)"), b.Version,
		b.Time.Format("2006-01-02 15:04:05"))
	fmt.Printf("The current %s is dropped: everything changed in it since then is lost.\n", db)
	if !yes && !confirm("Continue?") {
		fail("aborted")
	}
	if !exists(filepath.Join(HOME, "jars/"+b.Version+".jar")) { // before anything is dropped
		downloadJar(b.Version)
	}
	stopInstance(iid)
	// The rename is last: until it happens the backup is intact and the same command can run again.
	pinVersion(iid, b.Version)
	logf("Replacing %s with %s", db, b.DB)
	pgQuery(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, db), "")
	pgQuery(fmt.Sprintf(`ALTER DATABASE "%s" RENAME TO "%s"`, b.DB, db), "")
	pgQuery(fmt.Sprintf(`COMMENT ON DATABASE "%s" IS NULL`, db), "") // the rename keeps it
	startInstance(iid, false)
}
