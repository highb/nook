// Package web is the dashboard's HTTP side. It runs as the unprivileged nook-web user: it handles
// logins, sessions, invites and the UI, and asks the root helper for everything else.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sparkstonepdx/nook/internal/names"
	"github.com/sparkstonepdx/nook/internal/notfound"
	"github.com/sparkstonepdx/nook/internal/rpc"
)

type Server struct {
	Store   *Store
	Socket  string
	UI      fs.FS
	Version string // this process's own build, which the footer shows (the update state can be ahead of it)

	mu     sync.Mutex
	fails  map[string]*failState
	recent []time.Time     // every failed attempt in the last globalWindow
	good   map[string]bool // client keys that have logged in since start; not paused by the global limit

	tickets map[string]int64 // spent login tickets (nonce -> expiry), so each works once

	live *hub // the live watchers (live.go)

	userSyncOnce sync.Once
	userSyncCh   chan struct{} // wakes RunUserSync (link.go)
}

type failState struct {
	n     int
	last  time.Time // latest failure
	until time.Time // no tries before this
}

const (
	globalWindow = 15 * time.Minute
	globalMax    = 50 // failures in globalWindow (from any number of addresses) before new addresses are paused
)

var security = map[string]string{
	"X-Frame-Options": "DENY", "Referrer-Policy": "same-origin", "X-Content-Type-Options": "nosniff",
	"Content-Security-Policy": "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
}

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string       { return e.msg }
func fail(status int, msg string) error { return httpError{status, msg} }

// saveFailed keeps the file path out of the response; the log has the detail.
func saveFailed(err error) error {
	log.Printf("saving logins: %v", err)
	return fail(500, "Couldn't save that.")
}

type ctx struct {
	w      http.ResponseWriter
	r      *http.Request
	me     string
	ip     string
	body   map[string]any
	params map[string]string
}

func (c *ctx) str(k string) string {
	if v, ok := c.body[k].(string); ok {
		return v
	}
	return ""
}

type image struct {
	Type string
	Data []byte
}

type route struct {
	method string
	re     *regexp.Regexp
	keys   []string
	open   bool
	member bool // members (no dashboard, a few apps) may call it too; everything else is for admins
	fn     func(*ctx) (any, error)
}

func (s *Server) routes() []route {
	var rs []route
	add := func(method, pattern string, open bool, fn func(*ctx) (any, error)) {
		var keys []string
		re := regexp.MustCompile(`:(\w+)`).ReplaceAllStringFunc(pattern, func(m string) string { keys = append(keys, m[1:]); return `([^/]+)` })
		rs = append(rs, route{method, regexp.MustCompile("^" + re + "$"), keys, open, false, fn})
	}
	// for members as well as admins
	both := func(method, pattern string, fn func(*ctx) (any, error)) {
		add(method, pattern, false, fn)
		rs[len(rs)-1].member = true
	}
	// --- auth (open) ---
	add("GET", "/api/session", true, func(c *ctx) (any, error) {
		if c.me == "" {
			return map[string]any{"user": nil}, nil
		}
		u := s.Store.Users()[c.me]
		return map[string]any{"user": c.me, "admin": u.Admin(), "apps": orEmpty(u.Apps)}, nil
	})
	add("POST", "/api/login", true, func(c *ctx) (any, error) {
		user := c.str("user")
		if err := s.throttled(c.ip); err != nil {
			return nil, err
		}
		if !s.Store.CheckPassword(user, c.str("password")) {
			s.failed(c.ip)
			return nil, fail(401, "Wrong username or password.")
		}
		s.succeeded(c.ip)
		c.w.Header().Add("Set-Cookie", s.Store.SessionCookie(user, s.Store.Users()[user].Gen))
		return map[string]any{"user": user}, nil
	})
	add("POST", "/api/logout", true, func(c *ctx) (any, error) {
		c.w.Header().Add("Set-Cookie", ClearCookie)
		return map[string]any{}, nil
	})
	add("GET", "/api/invite", true, func(c *ctx) (any, error) {
		return map[string]any{"valid": s.Store.InviteValid(c.r.URL.Query().Get("t"))}, nil
	})
	add("POST", "/api/invite", true, func(c *ctx) (any, error) {
		user, pw := c.str("user"), c.str("password")
		if err := s.throttled(c.ip); err != nil {
			return nil, err
		}
		if !s.Store.InviteValid(c.str("token")) {
			s.failed(c.ip)
			return nil, fail(410, "This invite was already used or has expired.")
		}
		switch {
		case !names.DashboardUser(user):
			return nil, fail(400, "Username: 2-32 of a-z 0-9 . _ -")
		case s.Store.Users()[user].Hash != "":
			return nil, fail(400, "That username is taken.")
		case len(pw) < 12:
			return nil, fail(400, "Password needs 12+ characters.")
		case pw != c.str("password2"):
			return nil, fail(400, "Passwords don't match.")
		}
		u, err := s.Store.RedeemInvite(c.str("token"), user, pw)
		switch {
		case errors.Is(err, ErrInviteSpent):
			return nil, fail(410, "This invite was already used or has expired.")
		case errors.Is(err, ErrNameTaken):
			return nil, fail(400, "That username is taken.")
		case err != nil:
			return nil, saveFailed(err)
		}
		c.w.Header().Add("Set-Cookie", s.Store.SessionCookie(user, u.Gen))
		return map[string]any{"user": user}, nil
	})
	// --- users (handled here, not by root) ---
	add("GET", "/api/users", false, func(c *ctx) (any, error) {
		list := []map[string]any{}
		for name, u := range s.Store.Users() {
			list = append(list, map[string]any{"name": name, "created": u.Created, "invitedBy": u.InvitedBy, "me": name == c.me, "admin": u.Admin(), "apps": orEmpty(u.Apps)})
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["name"].(string) < list[j]["name"].(string) })
		return map[string]any{"users": list, "inviteHours": inviteHours}, nil
	})
	add("POST", "/api/users/invite", false, func(c *ctx) (any, error) {
		role, apps := c.role()
		return map[string]any{"link": "https://" + c.r.Host + "/invite?t=" + url.QueryEscape(s.Store.MakeRoleInvite(c.me, role, apps))}, nil
	})
	add("POST", "/api/users/:user/access", false, func(c *ctx) (any, error) {
		if c.params["user"] == c.me {
			return nil, fail(400, "You can't change your own access.")
		}
		role, apps := c.role()
		found, err := s.Store.SetAccess(c.params["user"], role, apps)
		if err != nil {
			return nil, saveFailed(err)
		}
		if !found {
			return nil, fail(404, "No such user.")
		}
		return map[string]any{}, nil
	})
	add("POST", "/api/users/:user/remove", false, func(c *ctx) (any, error) {
		if c.params["user"] == c.me {
			return nil, fail(400, "You can't remove yourself.")
		}
		found, err := s.Store.Remove(c.params["user"])
		if err != nil {
			return nil, saveFailed(err)
		}
		if !found {
			return nil, fail(404, "No such user.")
		}
		return map[string]any{}, nil
	})
	both("POST", "/api/password", func(c *ctx) (any, error) {
		pw := c.str("password")
		if len(pw) < 12 || pw != c.str("password2") {
			return nil, fail(400, "Passwords must match and be 12+ characters.")
		}
		u, err := s.Store.SetPassword(c.me, pw, "")
		if err != nil {
			return nil, saveFailed(err)
		}
		c.w.Header().Add("Set-Cookie", s.Store.SessionCookie(c.me, u.Gen))
		return map[string]any{}, nil
	})
	// --- everything else goes to the root helper ---
	helper := func(op string, params func(c *ctx) map[string]string, cmd bool) func(*ctx) (any, error) {
		return func(c *ctx) (any, error) {
			req := rpc.Request{Op: op, By: c.me}
			if params != nil {
				req.Params = params(c)
			}
			if op == "envApply" || op == "bind" || op == "storeInstall" || op == "backupSetup" || op == "serverSetup" {
				req.Set, req.Unset = map[string]string{}, []string{}
				if m, ok := c.body["set"].(map[string]any); ok {
					for k, v := range m {
						if sv, ok := v.(string); ok {
							req.Set[k] = sv
						}
					}
				}
				if a, ok := c.body["unset"].([]any); ok {
					for _, v := range a {
						if sv, ok := v.(string); ok {
							req.Unset = append(req.Unset, sv)
						}
					}
				}
			}
			var resp *rpc.Response
			var err error
			// another server's: X-Nook-Server names a linked server (links themselves are always this server's)
			if srv := c.r.Header.Get("X-Nook-Server"); srv != "" && !strings.HasPrefix(op, "link") {
				if resp, err = s.call(srv, c.me, req); err != nil {
					return nil, err
				}
			} else if resp, err = rpc.Call(s.Socket, req, 10*time.Minute); err != nil {
				return nil, fail(502, err.Error())
			}
			if resp.Error != "" {
				st := resp.Status
				if st == 0 {
					st = 400
				}
				return nil, fail(st, resp.Error)
			}
			if cmd {
				r := map[string]any{"ok": resp.OK, "code": resp.Code, "cmd": resp.Cmd, "out": resp.Out}
				if len(resp.Data) > 0 {
					r["data"] = resp.Data
				}
				return r, nil
			}
			return resp.Data, nil
		}
	}
	p := func(keys ...string) func(c *ctx) map[string]string {
		return func(c *ctx) map[string]string {
			m := map[string]string{}
			for _, k := range keys {
				if v, ok := c.params[k]; ok {
					m[k] = v
				} else if v := c.r.URL.Query().Get(k); v != "" {
					m[k] = v
				} else if v, ok := c.body[k]; ok {
					switch t := v.(type) {
					case string:
						m[k] = t
					case bool:
						m[k] = map[bool]string{true: "true", false: "false"}[t]
					case float64:
						m[k] = strings.TrimSuffix(strings.TrimRight(strings.TrimRight(fmtFloat(t), "0"), "."), ".")
					}
				}
			}
			return m
		}
	}
	add("GET", "/api/overview", false, helper("overview", nil, false))
	add("GET", "/api/headroom", false, helper("headroom", p("range"), false))
	add("POST", "/api/apps/:app/limits", false, helper("setLimits", p("app", "memory", "cpu", "tasks"), true))
	add("POST", "/api/apps", false, helper("createApp", p("name", "memory", "cpu", "tasks", "repo"), true))
	add("POST", "/api/apps/:app/delete", false, helper("deleteApp", p("app", "confirm"), true))
	add("POST", "/api/apps/:app/sync", false, helper("syncApp", p("app"), true))
	add("POST", "/api/sync-all", false, helper("syncAll", nil, true))
	add("POST", "/api/caddy/reload", false, helper("reloadCaddy", nil, true))
	add("POST", "/api/apps/:app/sites/:site/:op", false, helper("siteOp", p("app", "site", "op"), true))
	add("GET", "/api/apps/:app/sites/:site/logs", false, helper("siteLogs", p("app", "site"), false))
	add("GET", "/api/apps/:app/sync-log", false, helper("syncLog", p("app"), false))
	add("GET", "/api/apps/:app/instructions", false, helper("instructions", p("app", "site"), false))
	add("POST", "/api/apps/:app/repo", false, helper("setRepo", p("app", "repo"), false))
	add("POST", "/api/apps/:app/login", false, helper("setLogin", p("app", "on"), true))
	add("POST", "/api/apps/:app/ports", false, helper("setPorts", p("app", "ports", "revoke"), true))
	add("POST", "/api/apps/:app/move", false, s.moveApp)
	add("GET", "/api/links", false, helper("links", nil, false))
	add("POST", "/api/links/code", false, helper("linkCode", p("kind", "role"), false))
	add("GET", "/api/links/audit", false, helper("linkAudit", p("all"), false))
	add("POST", "/api/links/join", false, func(c *ctx) (any, error) {
		resp, err := rpc.Call(s.Socket, rpc.Request{Op: "linkJoin", By: c.me, Secret: c.str("code"), Params: map[string]string{"entity": c.str("entity")}}, time.Minute)
		if err != nil {
			return nil, fail(502, err.Error())
		}
		if resp.OK {
			s.kickUserSync()
		}
		return map[string]any{"ok": resp.OK, "code": resp.Code, "cmd": resp.Cmd, "out": resp.Out}, nil
	})
	add("POST", "/api/links/:id/remove", false, helper("linkRemove", p("id"), true))
	add("POST", "/api/servers/scan", false, helper("serverScan", p("host", "port", "user"), false))
	add("POST", "/api/servers/setup", false, helper("serverSetup", p("host", "port", "user", "fingerprint", "move", "publicKey", "noPassword", "keepKey", "address", "dns", "link", "own"), false))
	add("GET", "/api/servers/setup/info", false, helper("serverSetupInfo", nil, false))
	add("GET", "/api/servers/setup", false, helper("serverSetupStatus", nil, false))
	add("GET", "/api/system", false, helper("systemStatus", nil, false))
	add("POST", "/api/system/check", false, helper("systemCheck", nil, true))
	add("POST", "/api/system/update", false, helper("systemUpdate", p("security"), true))
	add("POST", "/api/system/auto", false, helper("systemAuto", p("on"), true))
	add("POST", "/api/system/restart", false, helper("systemRestart", p("confirm"), true))
	add("GET", "/api/store", false, helper("store", p("refresh"), false))
	add("GET", "/api/store/image/:catalog/:sha", false, func(c *ctx) (any, error) {
		resp, err := rpc.Call(s.Socket, rpc.Request{Op: "storeImage", By: c.me, Params: map[string]string{"catalog": c.params["catalog"], "sha": c.params["sha"]}}, time.Minute)
		if err != nil {
			return nil, fail(502, err.Error())
		}
		if resp.Error != "" {
			return nil, fail(404, resp.Error)
		}
		var img struct {
			Type string `json:"type"`
			Data []byte `json:"data"`
		}
		if json.Unmarshal(resp.Data, &img) != nil || (img.Type != "image/png" && img.Type != "image/jpeg") {
			return nil, fail(502, "bad image")
		}
		return image(img), nil
	})
	both("GET", "/api/directory", func(c *ctx) (any, error) {
		cs, err := s.directory(c.r.URL.Query().Get("fresh") == "1")
		if err != nil {
			return nil, fail(502, err.Error())
		}
		if u := s.Store.Users()[c.me]; !u.Admin() {
			// a member's launcher: the sites of their apps, without which app serves them
			mine := []card{}
			for _, cd := range cs {
				if u.CanUse(cd.App) && !cd.Preview {
					cd.App = ""
					mine = append(mine, cd)
				}
			}
			cs = mine
		}
		return map[string]any{"sites": cs}, nil
	})
	add("POST", "/api/directory/listed", false, helper("directorySet", p("host", "listed"), true))
	both("GET", "/api/directory/icon/:name", func(c *ctx) (any, error) {
		name := c.params["name"]
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveIcon(w, r, name) }), nil
	})
	add("GET", "/api/store/jobs", false, helper("storeJobs", nil, false))
	add("GET", "/api/backup", false, helper("backupStatus", nil, false))
	add("POST", "/api/apps/:app/disk", false, helper("appDisk", p("app"), false))
	add("POST", "/api/backup/setup", false, helper("backupSetup", p("repo", "key", "time", "keep"), false))
	add("POST", "/api/backup/run", false, helper("backupRun", nil, false))
	add("GET", "/api/backup/snapshots", false, helper("backupSnapshots", p("app", "from"), false))
	add("POST", "/api/apps/:app/restore", false, helper("backupRestore", p("app", "snapshot"), true))
	add("POST", "/api/apps/:app/backup-skip", false, helper("backupSkip", p("app", "skip"), true))
	add("POST", "/api/store/install", false, helper("storeInstall", p("catalog", "id", "app", "site", "policy", "version"), true))
	add("POST", "/api/store/catalogs", false, helper("catalogAdd", p("source"), false))
	add("POST", "/api/store/catalogs/:id/remove", false, helper("catalogRemove", p("id"), false))
	add("POST", "/api/store/:app/update", false, helper("storeUpdate", p("app", "force"), true))
	add("POST", "/api/store/:app/policy", false, helper("storePolicy", p("app", "policy"), false))
	add("POST", "/api/store/:app/packages", false, helper("storeServerPackages", p("app"), true))
	add("GET", "/api/services", false, helper("services", nil, false))
	add("POST", "/api/services/bind", false, helper("bind", p("app", "interface", "provider"), true))
	add("POST", "/api/services/unbind", false, helper("unbind", p("app", "interface"), true))
	add("POST", "/api/services/migrate", false, helper("migrate", p("app", "interface", "provider"), false))
	add("GET", "/api/apps/:app/tokens", false, helper("tokenList", p("app"), false))
	add("POST", "/api/apps/:app/tokens", false, helper("tokenCreate", p("app", "label"), false))
	add("POST", "/api/apps/:app/tokens/:id/revoke", false, helper("tokenRevoke", p("app", "id"), false))
	add("GET", "/api/apps/:app/env", false, helper("envGet", p("app", "scope"), false))
	add("POST", "/api/apps/:app/env", false, helper("envApply", p("app", "scope"), true))
	add("GET", "/api/domains", false, helper("domains", nil, false))
	add("POST", "/api/grants", false, helper("grant", p("op", "app", "kind", "name", "ports", "cloudflare"), true))
	add("POST", "/api/dns/plan", false, helper("dnsPlan", p("app", "domain"), false))
	add("POST", "/api/dns/set", false, helper("dnsSet", p("app", "domain"), true))
	add("GET", "/api/dns/own", false, helper("ownDNS", nil, false))
	add("POST", "/api/dns/own", false, helper("ownDNSSet", p("on"), true))
	add("POST", "/api/default-domain", false, helper("setDefaultDomain", p("domain"), true))
	add("POST", "/api/dashboard-host", false, helper("setDashboardHost", p("host"), true))
	add("POST", "/api/ip-access", false, helper("setIPAccess", p("on"), true))
	add("GET", "/api/not-found", false, helper("notFoundGet", nil, false))
	add("POST", "/api/not-found", false, helper("notFoundSet", p("html"), true))
	add("GET", "/api/certificates", false, helper("certs", nil, false))
	add("POST", "/api/certificates", false, helper("certSet", p("domain", "provider", "token"), true))
	add("POST", "/api/certificates/:domain/remove", false, helper("certRemove", p("domain"), true))
	add("POST", "/api/caddy/plugin", false, helper("caddyPlugin", p("provider"), true))
	add("POST", "/api/caddy/upgrade", false, helper("caddyUpgrade", nil, true))
	add("GET", "/api/update", false, helper("updateStatus", nil, false))
	both("GET", "/api/version", func(c *ctx) (any, error) { return map[string]string{"version": s.Version}, nil })
	add("POST", "/api/update", false, helper("updateNow", nil, true))
	add("POST", "/api/update/check", false, helper("updateCheck", nil, false))
	return rs
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// role reads {"admin": bool, "apps": [...]} from the body: an admin, or a member who may use apps.
func (c *ctx) role() (string, []string) {
	if admin, _ := c.body["admin"].(bool); admin {
		return "", nil
	}
	var apps []string
	if a, ok := c.body["apps"].([]any); ok {
		for _, v := range a {
			if s, ok := v.(string); ok {
				apps = append(apps, s)
			}
		}
	}
	return Member, apps
}

func fmtFloat(f float64) string {
	if f == math.Trunc(f) {
		return strings.TrimSuffix(strings.TrimSuffix(jsonNum(f), ".0"), ".")
	}
	return jsonNum(f)
}

func jsonNum(f float64) string { b, _ := json.Marshal(f); return string(b) }

// --- login throttle ---
// Each client (IPv4 address or IPv6 /64) gets 5 free tries, then waits 1s, 2s, 4s ... up to a minute between
// tries. The wait is enforced before the password is checked, so parallel guesses don't get around it. Across
// all clients, more than globalMax failures in globalWindow pauses logins from clients that haven't logged in
// successfully since the dashboard started (open sessions keep working).

func clientKey(ip string) string {
	if a := net.ParseIP(ip); a != nil && a.To4() == nil {
		return a.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip
}

func (s *Server) throttled(ip string) error {
	k, now := clientKey(ip), time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.fails[k]; f != nil && now.Before(f.until) {
		return fail(429, fmt.Sprintf("Too many tries. Wait %d seconds.", int(f.until.Sub(now).Seconds())+1))
	}
	s.prune(now)
	if len(s.recent) >= globalMax && !s.good[k] {
		return fail(429, "Logins are paused for a few minutes after many failed attempts. Try again later.")
	}
	return nil
}

func (s *Server) failed(ip string) {
	k, now := clientKey(ip), time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fails == nil {
		s.fails = map[string]*failState{}
	}
	f := s.fails[k]
	if f == nil {
		f = &failState{}
		s.fails[k] = f
	}
	f.n++
	f.last = now
	if f.n > 5 {
		f.until = now.Add(time.Duration(math.Min(60, math.Pow(2, math.Min(float64(f.n-6), 6)))) * time.Second)
	}
	s.recent = append(s.recent, now)
}

func (s *Server) succeeded(ip string) {
	k := clientKey(ip)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fails, k)
	if s.good == nil {
		s.good = map[string]bool{}
	}
	if len(s.good) < 1000 {
		s.good[k] = true
	}
}

// prune drops failures older than globalWindow and clients that have been quiet that long. Caller holds s.mu.
func (s *Server) prune(now time.Time) {
	i := 0
	for i < len(s.recent) && now.Sub(s.recent[i]) > globalWindow {
		i++
	}
	s.recent = s.recent[i:]
	for k, f := range s.fails {
		if now.Sub(f.last) > globalWindow && now.After(f.until) {
			delete(s.fails, k)
		}
	}
}

func clientIP(r *http.Request) string {
	// Only Caddy can connect (the socket is caddy-group only), and Caddy replaces any X-Forwarded-For a client sends.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for k, v := range security {
		w.Header().Set(k, v)
	}
	defer func() {
		if e := recover(); e != nil {
			log.Printf("panic: %v", e)
			writeJSON(w, 500, map[string]string{"error": "internal error"})
		}
	}()
	switch {
	case r.URL.Path == "/api/v1/login-check":
		s.loginCheck(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/.nook/"):
		s.nookPath(w, r)
		return
	case r.URL.Path == "/sso" && r.Method == "GET":
		s.sso(w, r)
		return
	case r.URL.Path == "/logout" && r.Method == "GET":
		s.logout(w, r)
		return
	}
	if r.URL.Path == "/api/v1/directory" || strings.HasPrefix(r.URL.Path, "/api/v1/directory/") {
		s.publicDirectory(w, r)
		return
	}
	if r.URL.Path == "/api/ws" {
		s.liveAPI(w, r)
		return
	}
	if r.URL.Path == "/api/v1/link/ws" {
		s.linkLive(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/link/") {
		s.linkAPI(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/pair/") {
		s.pairAPI(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		s.serveDeployAPI(w, r)
		return
	}
	if s.serveDocs(w, r) {
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		if r.Method != "GET" && r.Method != "HEAD" {
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
			return
		}
		s.serveUI(w, r)
		return
	}
	c := &ctx{w: w, r: r, ip: clientIP(r), body: map[string]any{}}
	if r.Method == "POST" {
		// only JSON posted from this site: a cross-site form can't send application/json without a CORS preflight
		origin, err := url.Parse(r.Header.Get("Origin"))
		if err != nil || origin.Host == "" || origin.Host != r.Host {
			writeJSON(w, 403, map[string]string{"error": "bad origin"})
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, 415, map[string]string{"error": "expected application/json"})
			return
		}
		// JSON bodies are small, but the 404 page can be a whole HTML file (notfound.Max, plus JSON escaping)
		limit := int64(20000)
		if r.URL.Path == "/api/not-found" {
			limit = 2*notfound.Max + 4096
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil || int64(len(b)) > limit {
			writeJSON(w, 413, map[string]string{"error": "too big"})
			return
		}
		if len(b) > 0 && json.Unmarshal(b, &c.body) != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
	}
	c.me = s.Store.SessionUser(r.Header.Get("Cookie"))
	for _, rt := range s.routes() {
		if rt.method != r.Method {
			continue
		}
		m := rt.re.FindStringSubmatch(r.URL.Path)
		if m == nil {
			continue
		}
		if !rt.open && c.me == "" {
			writeJSON(w, 401, map[string]string{"error": "Logged out."})
			return
		}
		if !rt.open && !rt.member && !s.Store.Users()[c.me].Admin() {
			writeJSON(w, 403, map[string]string{"error": "Only admins can do that."})
			return
		}
		c.params = map[string]string{}
		for i, k := range rt.keys {
			v, _ := url.PathUnescape(m[i+1])
			c.params[k] = v
		}
		res, err := rt.fn(c)
		if err != nil {
			if he, ok := err.(httpError); ok {
				writeJSON(w, he.status, map[string]string{"error": he.msg})
			} else {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
			}
			return
		}
		if f, ok := res.(http.HandlerFunc); ok { // writes its own response (directory icons)
			f(w, r)
			return
		}
		if img, ok := res.(image); ok {
			// named by its hash, so it never changes; private: only for logged-in users
			w.Header().Set("Content-Type", img.Type)
			w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
			w.WriteHeader(200)
			w.Write(img.Data)
			return
		}
		if raw, ok := res.(json.RawMessage); ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(200)
			w.Write(raw)
			return
		}
		writeJSON(w, 200, res)
		return
	}
	writeJSON(w, 404, map[string]string{"error": "not found"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	data, err := fs.ReadFile(s.UI, p)
	if p == "" || err != nil {
		p = "index.html" // SPA fallback
		data, err = fs.ReadFile(s.UI, p)
		if err != nil {
			http.Error(w, "dashboard UI missing", 500)
			return
		}
	}
	types := map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon", ".woff2": "font/woff2", ".json": "application/json", ".webmanifest": "application/manifest+json"}
	w.Header().Set("Content-Type", types[path.Ext(p)])
	if strings.HasPrefix(p, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Write(data)
}
