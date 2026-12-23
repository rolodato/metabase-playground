package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// --- Caddy ---------------------------------------------------------------------

// loopbackOnly is the first route: drop what does not come from this machine. A route and not a bind address,
// because macOS lets a normal user bind 443 on all interfaces but not on 127.0.0.1.
var loopbackOnly = map[string]any{"@id": "mbp-loopback", "terminal": true,
	"match":  []any{map[string]any{"not": []any{map[string]any{"remote_ip": map[string]any{"ranges": []any{"127.0.0.0/8", "::1"}}}}}},
	"handle": []any{map[string]any{"handler": "static_response", "abort": true}}}

// ownOrigin matches a page of ours (the SDK playground of an instance, say). Only these get the CORS headers below;
// for any other origin Metabase answers itself, from its own embedding-app-origins settings.
var ownOrigin = map[string]any{"Origin": map[string]any{
	"pattern": `^https://([a-z0-9-]+\.)*` + strings.ReplaceAll(DOMAIN, ".", `\.`) + `(:[0-9]+)?$`}}

// stripAuthCookie keeps the dashboard's login out of the instances: they have no use for it.
var stripAuthCookie = map[string]any{"replace": map[string]any{"Cookie": []any{
	map[string]any{"search_regexp": authCookie + `=[^;]*(; *)?`, "replace": ""}}}}

var CORS = map[string]any{"Access-Control-Allow-Origin": []any{"{http.request.header.Origin}"}, "Vary": []any{"Origin"},
	"Access-Control-Expose-Headers": []any{"Authorization"}, "Access-Control-Allow-Credentials": []any{"true"}}

var CORS_PREFLIGHT = corsPreflight()

func corsPreflight() map[string]any {
	m := map[string]any{}
	for k, v := range CORS {
		m[k] = v
	}
	m["Access-Control-Allow-Methods"] = []any{"GET, POST, PUT, PATCH, DELETE"}
	m["Access-Control-Max-Age"] = []any{"3600"}
	m["Access-Control-Allow-Headers"] = []any{"Content-Type, Authorization, X-Api-Key, X-Metabase-Anti-CSRF-Token, X-Metabase-Client, " +
		"X-Metabase-Client-Identifier, X-Metabase-Client-React-Version, X-Metabase-Client-Version, X-Metabase-Data-App-Dev, X-Metabase-Embed-Referrer, X-Metabase-Embedded, X-Metabase-Embedded-Preview, " +
		"X-Metabase-Locale, X-Metabase-SDK-JWT-Hash, X-Metabase-Session, X-Metabase-Version"}
	return m
}

func caddyRoutes() []map[string]any {
	var routes []map[string]any
	err := catch(func() {
		must(json.Unmarshal(caddyAPI("GET", "/config/apps/http/servers/srv0/routes", nil), &routes))
	})
	if err != nil {
		return nil
	}
	return routes
}

func caddyRunning() bool {
	return catch(func() { caddyAPI("GET", "/config/", nil) }) == nil
}

// httpsPort is the port Caddy serves HTTPS on: 443, else the fallback caddyListen recorded.
// Read from disk on every call, because `mbp serve` outlives the Caddy it started with.
func httpsPort() int {
	b, _ := os.ReadFile(HTTPS_PORT_FILE)
	if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
		return p
	}
	return 443
}

// uiHost is DOMAIN as it goes in a URL: with the port, unless it is the default one.
// Every https URL is built from it ("https://<label>." + uiHost()).
func uiHost() string { return hostWithPort(httpsPort()) }

func hostWithPort(port int) string {
	if port == 443 {
		return DOMAIN
	}
	return fmt.Sprintf("%s:%d", DOMAIN, port)
}

// httpsPorts is the order caddyListen tries: the port already in use by bookmarks and running
// instances (their MB_SITE_URL has it), then 443, then 8443 and up, so a fallback is predictable.
func httpsPorts(last int) []int {
	ports := []int{last}
	if last != 443 {
		ports = append(ports, 443)
	}
	for p := 8443; p < 8543; p++ {
		if p != last {
			ports = append(ports, p)
		}
	}
	return ports
}

// caddyListen loads the base config on the first port Caddy can bind. Caddy is the one to
// ask: a normal user cannot bind 443 on most Linuxes, but its own binary may be allowed to.
func caddyListen() {
	last, known := httpsPort(), exists(HTTPS_PORT_FILE)
	for _, p := range httpsPorts(last) {
		if portInUse(p) { // Caddy binds with SO_REUSEPORT, so it can "succeed" next to another server
			continue
		}
		err := catch(func() {
			caddyAPI("POST", "/load", map[string]any{"apps": map[string]any{
				"pki":  map[string]any{"certificate_authorities": map[string]any{"local": map[string]any{"install_trust": OS != "windows"}}},
				"tls":  map[string]any{"automation": map[string]any{"policies": []any{map[string]any{"issuers": []any{map[string]any{"module": "internal"}}}}}},
				"http": map[string]any{"https_port": p, "servers": map[string]any{"srv0": map[string]any{"listen": []any{fmt.Sprintf(":%d", p)}, "automatic_https": map[string]any{"disable_redirects": true}, "routes": []any{loopbackOnly}}}}}})
		})
		if err != nil {
			if strings.Contains(err.Error(), "bind:") {
				continue
			}
			caddyStop() // else the next call finds a Caddy that runs but serves nothing
			panic(err)
		}
		writeFile(HTTPS_PORT_FILE, strconv.Itoa(p))
		if OS == "windows" { // there, installing the CA opens a dialog, and /load would wait for its answer
			logf("If the browser does not trust the certificate, run: %s trust", tool("caddy", ""))
		}
		if p != 443 {
			logf("Port 443 is not available, using %d: https://%s (http://localhost:%d always has the links)", p, uiHost(), UI_PORT)
		}
		if known && p != last { // not on a first start: nothing has the old port
			warnf("the HTTPS port changed from %d to %d: restart the instances that are running", last, p)
		}
		return
	}
	caddyStop()
	fail("no port for HTTPS: 443 and 8443-8542 are all unavailable")
}

func ensureCaddy() {
	defer lock("caddy")() // two at once would start two, and load the base config over the other's routes
	if !caddyRunning() {
		logf("Starting Caddy")
		// `caddy run` through spawn, not `caddy start`: that one forks a plain child, which on
		// Windows stays in the terminal's console and dies when it closes. cwd HOME, so no
		// stray Caddyfile in the caller's directory is picked up.
		log := filepath.Join(HOME, "caddy.log")
		spawn([]string{tool("caddy", ""), "run"}, log, filepath.Join(HOME, "caddy.pid"), map[string]string{"CADDY_ADMIN": CADDY_ADMIN}, HOME)
		for i := 0; !caddyRunning(); i++ {
			if i == 100 {
				fail("Caddy did not start, see %s", log)
			}
			time.Sleep(100 * time.Millisecond)
		}
		caddyListen()
	}
	addUIRoute()
}

func removeRoute(rid string) {
	catch(func() { caddyAPI("DELETE", "/id/"+rid, nil) })
}

func addRouteJSON(route map[string]any) {
	defer lock("caddy-routes")() // between the two calls another mbp could add the same @id; not "caddy", which ensureCaddy holds
	removeRoute(route["@id"].(string))
	caddyAPI("POST", "/config/apps/http/servers/srv0/routes", route)
}

func addAppRoute(rid, hostLabel string, appPort int) {
	defer ensureCatchall()
	upstream := []any{map[string]any{"dial": fmt.Sprintf("localhost:%d", appPort)}}
	addRouteJSON(map[string]any{"@id": rid, "match": []any{map[string]any{"host": []any{hostLabel + "." + DOMAIN}}}, "terminal": true, "handle": []any{map[string]any{"handler": "subroute", "routes": []any{
		map[string]any{"match": []any{map[string]any{"method": []any{"OPTIONS"}, "header_regexp": ownOrigin}}, "handle": []any{map[string]any{"handler": "headers", "response": map[string]any{"set": CORS_PREFLIGHT}}, map[string]any{"handler": "static_response", "status_code": 204}}},
		map[string]any{"match": []any{map[string]any{"header_regexp": ownOrigin}}, "handle": []any{map[string]any{"handler": "headers", "response": map[string]any{"set": CORS}},
			map[string]any{"handler": "reverse_proxy", "upstreams": upstream, "headers": map[string]any{"request": stripAuthCookie,
				"response": map[string]any{"delete": []any{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Expose-Headers"}}}}}},
		map[string]any{"handle": []any{map[string]any{"handler": "reverse_proxy", "upstreams": upstream, "headers": map[string]any{"request": stripAuthCookie}}}}}}}})
}

func addSimpleRoute(rid, hostname string, port int, flush bool) {
	h := map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": fmt.Sprintf("localhost:%d", port)}}}
	if flush {
		h["flush_interval"] = -1
	}
	addRouteJSON(map[string]any{"@id": rid, "match": []any{map[string]any{"host": []any{hostname}}}, "handle": []any{h}, "terminal": true})
}

func addUIRoute() {
	uiEnsure()
	addSimpleRoute(UI_ROUTE, DOMAIN, UI_PORT, true)
	ensureCatchall()
}

// ensureCatchall keeps `*.metabase.localhost` -> mbp as the LAST route so real instance routes win.
func ensureCatchall() {
	routes := caddyRoutes()
	if len(routes) > 0 {
		if id, _ := routes[len(routes)-1]["@id"].(string); id == CATCHALL {
			return
		}
	}
	addSimpleRoute(CATCHALL, "*."+DOMAIN, UI_PORT, true)
}

func caddyStop() {
	catch(func() { caddyAPI("POST", "/stop", nil) })
}
