package main

import (
	"os"
	"path/filepath"
	"strings"
)

// --- premium token ---------------------------------------------------------------
// EE jars need a real premium token: Metabase checks it with the store. mbp only passes it on.

func premiumFile() string { return filepath.Join(SECRETS, "premium-token") }

func instancePremiumFile(iid string) string { return filepath.Join(instanceDir(iid), "premium-token") }

// premiumToken is the token an instance starts with, "" when there is none: its own, else
// MB_PREMIUM_EMBEDDING_TOKEN, else the one for all instances.
func premiumToken(iid string) string {
	read := func(path string) string {
		if !exists(path) {
			return ""
		}
		return strings.TrimSpace(readFile(path))
	}
	return or(read(instancePremiumFile(iid)), or(os.Getenv("MB_PREMIUM_EMBEDDING_TOKEN"), read(premiumFile())))
}

// requirePremiumToken stops an EE start that cannot succeed: without a token, Metabase refuses config.yml and exits.
func requirePremiumToken(iid string) {
	if premiumToken(iid) != "" || (!isDev(iid) && editionOf(instanceVersion(iid, true)) == "oss") {
		return
	}
	fail("metabase-%s needs a premium token: `mbp token <token>` for all instances, `mbp token <token> --instance %s` for this one, "+
		"or MB_PREMIUM_EMBEDDING_TOKEN", iid, iid)
}

// savePremiumToken writes the token of one instance, or of all when iid is "".
func savePremiumToken(tok, iid string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		fail("the token is empty")
	}
	path := premiumFile()
	if iid != "" {
		checkID(iid)
		path = instancePremiumFile(iid)
	}
	must(os.MkdirAll(filepath.Dir(path), 0o700))
	must(os.WriteFile(path, []byte(tok+"\n"), 0o600))
	must(os.Chmod(path, 0o600))
	logf("premium token saved in %s (applied on next start)", path)
}

// selftestPremium checks which token wins.
func selftestPremium() {
	home, secrets, old := HOME, SECRETS, os.Getenv("MB_PREMIUM_EMBEDDING_TOKEN")
	tmp := must1(os.MkdirTemp("", "mbp-premium"))
	defer func() {
		HOME, SECRETS = home, secrets
		os.Setenv("MB_PREMIUM_EMBEDDING_TOKEN", old)
		os.RemoveAll(tmp)
	}()
	HOME, SECRETS = tmp, filepath.Join(tmp, "secrets")
	os.Setenv("MB_PREMIUM_EMBEDDING_TOKEN", "")
	expect := func(want string) {
		if got := premiumToken("66"); got != want {
			fail("premium token: got %q, want %q", got, want)
		}
	}
	mkdirAll(instanceDir("66"))
	writeFile(filepath.Join(instanceDir("66"), "version"), "v1.66.2\n")
	expect("")
	if catch(func() { requirePremiumToken("66") }) == nil {
		fail("premium token: an EE instance may start without one")
	}
	must(os.MkdirAll(SECRETS, 0o700))
	must(os.WriteFile(premiumFile(), []byte("all\n"), 0o600))
	expect("all")
	os.Setenv("MB_PREMIUM_EMBEDDING_TOKEN", "env")
	expect("env")
	must(os.WriteFile(instancePremiumFile("66"), []byte("own\n"), 0o600))
	expect("own")
	requirePremiumToken("66")
}
