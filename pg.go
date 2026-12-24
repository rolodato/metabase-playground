package main

// --- Postgres ------------------------------------------------------------------

import (
	"bytes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func pgBin(name string) string {
	return tool("pg", name)
}

// pgPass is the superuser's password; pgEnsure gives it to the cluster.
func pgPass() string { return env("MB_DB_PASS", secret("postgres")) }

// pgHBA is the cluster's pg_hba.conf: a password on every connection, the Unix socket too. The hash in it tells
// pgEnsure whether the cluster has the current password (the file is 0600, in a 0700 directory).
func pgHBA() string {
	return fmt.Sprintf(`# written by mbp; password %x
local all all scram-sha-256
host all all 127.0.0.1/32 scram-sha-256
host all all ::1/128 scram-sha-256
`, sha256.Sum256([]byte(pgPass())))
}

const pgBadPassword = "password authentication failed"

// scram answers the server's first SCRAM-SHA-256 message (RFC 5802): the client's final message, and the final
// message a server that knows the password must send back.
func scram(pass, clientFirst, nonce, serverFirst string) (final, wantServer string) {
	attr := map[string]string{}
	for _, kv := range strings.Split(serverFirst, ",") {
		k, v, _ := strings.Cut(kv, "=")
		attr[k] = v
	}
	salt, err := base64.StdEncoding.DecodeString(attr["s"])
	iter, err2 := strconv.Atoi(attr["i"])
	if err != nil || err2 != nil || iter < 1 || !strings.HasPrefix(attr["r"], nonce) {
		fail("postgres sent a bad SCRAM message")
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	salted := must1(pbkdf2.Key(sha256.New, pass, salt, iter, sha256.Size))
	final = "c=biws,r=" + attr["r"] // biws = "n,,": no channel binding
	auth := clientFirst + "," + serverFirst + "," + final
	proof := mac(salted, "Client Key")
	stored := sha256.Sum256(proof)
	for i, b := range mac(stored[:], auth) {
		proof[i] ^= b
	}
	b64 := base64.StdEncoding.EncodeToString
	return final + ",p=" + b64(proof), "v=" + b64(mac(mac(salted, "Server Key"), auth))
}

// selftestScram checks scram against the example in RFC 7677.
func selftestScram() {
	nonce := "rOprNGfwEbeRWgbNEkqO"
	final, server := scram("pencil", "n=user,r="+nonce, nonce,
		"r="+nonce+"%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	if !strings.HasSuffix(final, ",p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=") ||
		server != "v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		fail("scram: %s %s", final, server)
	}
}

// pgQuery runs one SQL statement over the Postgres wire protocol (SCRAM auth) and returns the rows as
// lists of strings (a nil element is SQL NULL).
// Stdlib only, so the managed Postgres needs no psql. fail()s on a server error, and on not being
// reachable (pgEnsure catch()es both while the server starts).
// db == "" means "postgres".
func pgQuery(sql, db string) [][]*string {
	if db == "" {
		db = "postgres"
	}
	const timeout = 30 * time.Second
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", PG_PORT), timeout)
	if err != nil {
		fail("postgres not reachable on 127.0.0.1:%d: %s", PG_PORT, err)
	}
	defer c.Close()

	send := func(t byte, body []byte) {
		buf := []byte{}
		if t != 0 {
			buf = append(buf, t)
		}
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(body)+4))
		buf = append(buf, body...)
		c.SetDeadline(time.Now().Add(timeout))
		if _, err := c.Write(buf); err != nil {
			fail("postgres not reachable: %s", err)
		}
	}
	recvN := func(n int) []byte {
		out := make([]byte, 0, n)
		for len(out) < n {
			chunk := make([]byte, n-len(out))
			c.SetDeadline(time.Now().Add(timeout))
			k, err := c.Read(chunk)
			if k == 0 || err != nil {
				fail("postgres closed the connection")
			}
			out = append(out, chunk[:k]...)
		}
		return out
	}
	recv := func() (byte, []byte) {
		head := recvN(5)
		return head[0], recvN(int(binary.BigEndian.Uint32(head[1:])) - 4)
	}

	startup := binary.BigEndian.AppendUint32(nil, 196608)
	startup = append(startup, fmt.Sprintf("user\x00%s\x00database\x00%s\x00\x00", PG_USER, db)...)
	send(0, startup)

	var rows [][]*string
	nonce := rand.Text()
	clientFirst, wantServer := "n=,r="+nonce, "" // no name: Postgres takes the one in the startup message
	errMsg := ""
	for _, phase := range []string{"startup", "query"} {
		if phase == "query" {
			send('Q', append([]byte(sql), 0))
		}
		for {
			t, body := recv()
			if t == 'Z' {
				break
			}
			switch {
			case t == 'E':
				fields := map[string]string{}
				for _, f := range strings.Split(string(body), "\x00") {
					if f != "" {
						fields[f[:1]] = f[1:]
					}
				}
				errMsg = string(body)
				if m, ok := fields["M"]; ok {
					errMsg = m
				}
				if phase == "startup" { // e.g. unknown database: the server closes without ReadyForQuery
					fail("postgres: %s", errMsg)
				}
			case t == 'R':
				switch code, data := binary.BigEndian.Uint32(body[:4]), body[4:]; code {
				case 0: // logged in
				case 10: // SASL: the server's mechanisms
					if !bytes.Contains(data, []byte("SCRAM-SHA-256\x00")) {
						fail("postgres offers no SCRAM-SHA-256: %q", data)
					}
					first := "n,," + clientFirst
					send('p', append(binary.BigEndian.AppendUint32([]byte("SCRAM-SHA-256\x00"), uint32(len(first))), first...))
				case 11:
					var final string
					final, wantServer = scram(pgPass(), clientFirst, nonce, string(data))
					send('p', []byte(final))
				case 12:
					if wantServer == "" || !hmac.Equal(data, []byte(wantServer)) {
						fail("the server on port %d does not know the postgres password", PG_PORT)
					}
				default:
					fail("postgres asked for an unknown authentication method (%d)", code)
				}
			case t == 'D':
				n, pos := int(binary.BigEndian.Uint16(body[:2])), 2
				row := make([]*string, 0, n)
				for i := 0; i < n; i++ {
					ln := int(int32(binary.BigEndian.Uint32(body[pos : pos+4])))
					pos += 4
					if ln < 0 {
						row = append(row, nil)
					} else {
						s := string(body[pos : pos+ln])
						row = append(row, &s)
						pos += ln
					}
				}
				rows = append(rows, row)
			}
		}
		if errMsg != "" {
			fail("postgres: %s", errMsg)
		}
	}
	send('X', nil)
	return rows
}

// pgOne reports whether rows are exactly [["1"]].
func pgOne(rows [][]*string) bool {
	return len(rows) == 1 && len(rows[0]) == 1 && rows[0][0] != nil && *rows[0][0] == "1"
}

func pgRunning() bool {
	ok := false
	if catch(func() { ok = runOK(pgBin("pg_ctl"), "-D", PG_DATA, "status") }) != nil {
		return false
	}
	return ok
}

func pgEnsure() {
	defer lock("postgres")()
	if !exists(filepath.Join(PG_DATA, "PG_VERSION")) {
		logf("Initializing Postgres cluster at %s", PG_DATA)
		mkdirAll(PG_SOCK)
		pw := filepath.Join(PG_SOCK, ".pw")
		must(os.WriteFile(pw, []byte(pgPass()), 0o600))
		defer os.Remove(pw)
		run(pgBin("initdb"), "-D", PG_DATA, "-U", PG_USER, "--auth=scram-sha-256", "--pwfile="+pw, "--encoding=UTF8")
		must(os.WriteFile(filepath.Join(PG_DATA, "pg_hba.conf"), []byte(pgHBA()), 0o600))
	}
	if !pgRunning() {
		if portInUse(PG_PORT) {
			fail("port %d already in use but it isn't our cluster (Docker Postgres still running?)", PG_PORT)
		}
		if readFile(filepath.Join(PG_DATA, "pg_hba.conf")) != pgHBA() {
			pgSetPassword()
		}
		logf("Starting Postgres on localhost:%d", PG_PORT)
		opts := fmt.Sprintf("-p %d -c listen_addresses=localhost", PG_PORT)
		if OS != "windows" { // no socket there by default, and its path may have spaces
			opts += " -c unix_socket_directories=" + PG_SOCK
		}
		// not run(): on Windows the server inherits the output pipe, so run() would wait for the server to exit
		if !runOK(pgBin("pg_ctl"), "-D", PG_DATA, "-l", PG_LOG, "-w", "-o", opts, "start") {
			fail("pg_ctl start failed; see %s", PG_LOG)
		}
	}
	for {
		err := catch(func() { pgQuery("SELECT 1", "") })
		if err == nil {
			return
		}
		if strings.Contains(err.Error(), pgBadPassword) {
			fail("Postgres runs with a different password than MB_DB_PASS or %s; `mbp down`, then start again, sets it", filepath.Join(SECRETS, "postgres"))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// pgSetPassword gives the stopped cluster our password and pg_hba.conf. Single-user mode needs no login, so this also
// works when secrets/postgres was deleted.
// Windows refuses it to an administrator; a new cluster gets its password from initdb, which has no such limit.
func pgSetPassword() {
	cmd := exec.Command(pgBin("postgres"), "--single", "-c", "exit_on_error=true", "-D", PG_DATA, "postgres")
	cmd.Env = childEnv(nil)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'\n", PG_USER, strings.ReplaceAll(pgPass(), "'", "''")))
	if out, err := cmd.CombinedOutput(); err != nil {
		fail("could not set the Postgres password: %s: %s", err, out)
	}
	must(os.WriteFile(filepath.Join(PG_DATA, "pg_hba.conf"), []byte(pgHBA()), 0o600))
}

func pgStop() {
	if !pgRunning() {
		logf("Postgres not running")
		return
	}
	logf("Stopping Postgres")
	run(pgBin("pg_ctl"), "-D", PG_DATA, "-m", "fast", "stop")
}

// psql is interactive psql from PATH (the managed Postgres ships none); `mbp sql <stmt>` works without it.
func psql(args ...string) {
	p, err := exec.LookPath("psql")
	if err != nil {
		fail("psql not on PATH; use `mbp sql '<statement>'` or install a postgres client")
	}
	argv := append([]string{"-h", "localhost", "-p", fmt.Sprint(PG_PORT), "-U", PG_USER}, args...)
	cmd := exec.Command(p, argv...)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+pgPass())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Run()
	os.Exit(cmd.ProcessState.ExitCode()) // mbp exits with psql's status
}

func ensureDB(db string) {
	if !pgOne(pgQuery(fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname='%s'", db), "")) {
		logf("Creating database %s", db)
		pgQuery(fmt.Sprintf(`CREATE DATABASE "%s"`, db), "")
	}
}

func resetDB(db string) {
	logf("Dropping and recreating database %s", db)
	pgQuery(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, db), "")
	pgQuery(fmt.Sprintf(`CREATE DATABASE "%s"`, db), "")
}
