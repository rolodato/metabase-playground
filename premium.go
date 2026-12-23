package main

import (
	"os"
	"path/filepath"
	"strings"
)

// --- premium token ---------------------------------------------------------------
// Metabase checks the token with the store; mbp only passes it on. EE jars start without one, but then refuse config.yml.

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

// configPath is the config file Metabase gets. Without a token an EE jar refuses config.yml and exits, so it gets a file
// that does not exist: with the variable unset, it would find config.yml in its working directory.
func configPath(iid string) string {
	path := instanceConfig(iid)
	if premiumToken(iid) == "" {
		return path + ".needs-token"
	}
	return path
}

// warnNoToken says what an EE instance lacks without a token.
func warnNoToken(iid string) {
	if premiumToken(iid) == "" && editionOf(instanceVersion(iid)) == "ee" {
		logf("No premium token: metabase-%s starts without config.yml (no test users, API key or SSO). "+
			"To apply it: mbp token <token>, then mbp restart -n %s", iid, iid)
	}
}

// requireSSO stops a login that cannot succeed: config.yml sets up JWT SSO, and only EE with a token gets it.
func requireSSO(iid string) {
	if editionOf(instanceVersion(iid)) == "oss" {
		fail("metabase-%s is Metabase OSS, which has no JWT SSO; log in at %s", iid, instanceURL(iid))
	}
	if premiumToken(iid) == "" {
		fail("metabase-%s has no premium token, so it has no SSO; log in at %s, or: mbp token <token>, then mbp restart -n %s",
			iid, instanceURL(iid), iid)
	}
}

// savePremiumToken writes the token of one instance, or of all when iid is "".
func savePremiumToken(tok, iid string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		fail("the token is empty")
	}
	path := premiumFile()
	if iid != "" {
		checkName(iid)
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
	if p := configPath("66"); p == instanceConfig("66") || exists(p) {
		fail("premium token: without one, Metabase gets the config file %s", p)
	}
	if catch(func() { requireSSO("66") }) == nil {
		fail("premium token: mbp login works without one")
	}
	must(os.MkdirAll(SECRETS, 0o700))
	must(os.WriteFile(premiumFile(), []byte("all\n"), 0o600))
	expect("all")
	os.Setenv("MB_PREMIUM_EMBEDDING_TOKEN", "env")
	expect("env")
	must(os.WriteFile(instancePremiumFile("66"), []byte("own\n"), 0o600))
	expect("own")
	requireSSO("66")
	if p := configPath("66"); p != instanceConfig("66") {
		fail("premium token: with one, Metabase gets the config file %s", p)
	}
}
