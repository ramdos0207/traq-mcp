package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
)

// Only the OpenAI ChatGPT connector callbacks may receive a code. Never fetch
// client-supplied URLs. The selected URI must also match registration exactly.
var chatCallback = regexp.MustCompile(`^https://chatgpt\.com/(connector_platform_oauth_redirect|connector/oauth/[a-zA-Z0-9_-]{1,160})$`)
var challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

const authCookie = "__Host-traq-consent"

func replyJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, code string) {
	replyJSON(w, 400, object{"error": code})
}

func (a *chatGPT) routes(mux *http.ServeMux) {
	metadata := func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, 200, object{"resource": a.resource, "resource_name": "traQ Bot", "authorization_servers": []string{a.issuer}, "scopes_supported": []string{"traq", "offline_access"}, "bearer_methods_supported": []string{"header"}})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", metadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", metadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, 200, object{
			"issuer": a.issuer, "authorization_endpoint": a.issuer + "/oauth/authorize", "token_endpoint": a.issuer + "/oauth/token",
			"registration_endpoint":    a.issuer + "/oauth/register",
			"scopes_supported":         []string{"traq", "offline_access"},
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
			"code_challenge_methods_supported":      []string{"S256"}, "authorization_response_iss_parameter_supported": true,
		})
	})
	route := func(pattern string, lim *rate.Limiter, f http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "same-origin")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' https://chatgpt.com")
			if !lim.Allow() {
				w.Header().Set("Retry-After", "10")
				replyJSON(w, 429, object{"error": "temporarily_unavailable"})
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
			f(w, r)
		})
	}
	route("POST /oauth/register", a.registerLimit, a.register)
	route("GET /oauth/authorize", a.authLimit, a.authorize)
	route("POST /oauth/approve", a.authLimit, a.approve)
	route("POST /oauth/token", a.tokenLimit, a.token)
}

func (a *chatGPT) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Redirects []string `json:"redirect_uris"`
		Method    string   `json:"token_endpoint_auth_method"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Redirects) < 1 || len(req.Redirects) > 4 {
		oauthError(w, "invalid_client_metadata")
		return
	}
	for _, s := range req.Redirects {
		if !chatCallback.MatchString(s) {
			oauthError(w, "invalid_redirect_uri")
			return
		}
	}
	if req.Method == "" {
		req.Method = "client_secret_basic"
	}
	if !slices.Contains([]string{"none", "client_secret_basic", "client_secret_post"}, req.Method) {
		oauthError(w, "invalid_client_metadata")
		return
	}
	id := rand.Text()
	c := oauthClient{Issuer: a.issuer, Method: req.Method, Redirects: req.Redirects, LastUsed: time.Now().Unix()}
	response := object{"client_id": id, "client_id_issued_at": c.LastUsed, "redirect_uris": c.Redirects, "token_endpoint_auth_method": c.Method, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "scope": "traq offline_access"}
	if c.Method != "none" {
		secret := rand.Text() + rand.Text()
		c.SecretHash = secretHash(secret)
		response["client_secret"] = secret
		response["client_secret_expires_at"] = 0
	}
	if err := a.registerClient(id, c); err != nil {
		replyJSON(w, 503, object{"error": "temporarily_unavailable"})
		return
	}
	replyJSON(w, 201, response)
}

func unique(values url.Values) bool {
	for _, items := range values {
		if len(items) != 1 {
			return false
		}
	}
	return true
}

func (a *chatGPT) callback(w http.ResponseWriter, r *http.Request, p approval, code, denied string) {
	q := url.Values{"iss": {a.issuer}}
	if p.State != "" {
		q.Set("state", p.State)
	}
	if denied != "" {
		q.Set("error", denied)
	} else {
		q.Set("code", code)
	}
	http.Redirect(w, r, p.Redirect+"?"+q.Encode(), http.StatusSeeOther)
}

func (a *chatGPT) authorize(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	p := approval{Client: q.Get("client_id"), Redirect: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"), Scope: q.Get("scope"), Deadline: time.Now().Add(10 * time.Minute)}
	if err != nil || !unique(q) || !chatCallback.MatchString(p.Redirect) || len(p.State) > 4096 {
		oauthError(w, "invalid_request")
		return
	}
	err = a.db.View(func(tx *bolt.Tx) error {
		c, err := a.client(tx, p.Client)
		if err != nil || !slices.Contains(c.Redirects, p.Redirect) {
			return errGrant
		}
		return nil
	})
	if err != nil {
		oauthError(w, "invalid_client")
		return
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !challengePattern.MatchString(p.Challenge) {
		a.callback(w, r, p, "", "invalid_request")
		return
	}
	if q.Get("resource") != a.resource {
		a.callback(w, r, p, "", "invalid_target")
		return
	}
	if p.Scope == "" {
		p.Scope = "traq offline_access"
	}
	scopes := strings.Fields(p.Scope)
	if len(scopes) > 2 || !slices.Contains(scopes, "traq") || (len(scopes) == 2 && !slices.Contains(scopes, "offline_access")) {
		a.callback(w, r, p, "", "invalid_scope")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range []map[string]approval{a.codes, a.requests} {
		for k, v := range m {
			if time.Now().After(v.Deadline) {
				delete(m, k)
			}
		}
	}
	if len(a.requests) >= 256 {
		replyJSON(w, 429, object{"error": "temporarily_unavailable"})
		return
	}
	nonce := rand.Text()
	a.requests[nonce] = p
	http.SetCookie(w, &http.Cookie{Name: authCookie, Value: nonce, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = consentPage.Execute(w, object{"Nonce": nonce, "ReadOnly": a.readOnly})
}

func (a *chatGPT) approve(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(authCookie)
	if err != nil || r.Header.Get("Origin") != a.issuer || r.ParseForm() != nil || !unique(r.PostForm) || cookie.Value != r.PostForm.Get("request_id") {
		http.Error(w, "認可画面を ChatGPT から開き直してください。", 403)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.requests[cookie.Value]
	if !ok || time.Now().After(p.Deadline) {
		http.Error(w, "認可の期限が切れました。ChatGPT からやり直してください。", 400)
		return
	}
	if r.PostForm.Get("action") == "deny" {
		delete(a.requests, cookie.Value)
		a.callback(w, r, p, "", "access_denied")
		return
	}
	if !secretMatches(strings.TrimSpace(r.PostForm.Get("pairing")), a.pairingHash) || time.Now().After(a.pairingUntil) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(403)
		_ = consentPage.Execute(w, object{"Nonce": cookie.Value, "ReadOnly": a.readOnly, "Error": true})
		return
	}
	a.pairingHash = ""
	delete(a.requests, cookie.Value)
	p.Deadline = time.Now().Add(90 * time.Second)
	p.ReadOnly = a.readOnly || r.PostForm.Get("access") != "write"
	code := rand.Text() + rand.Text()
	a.codes[secretHash(code)] = p
	a.callback(w, r, p, code, "")
}

func (a *chatGPT) token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil || !unique(r.PostForm) {
		oauthError(w, "invalid_request")
		return
	}
	f := r.PostForm
	id, secret := f.Get("client_id"), f.Get("client_secret")
	method := "none"
	if name, pass, ok := r.BasicAuth(); ok {
		if (id != "" && id != name) || secret != "" {
			oauthError(w, "invalid_client")
			return
		}
		id, secret, method = name, pass, "client_secret_basic"
	} else if secret != "" {
		method = "client_secret_post"
	}
	if target := f.Get("resource"); target != "" && target != a.resource {
		oauthError(w, "invalid_target")
		return
	}
	grant := f.Get("grant_type")
	if grant != "authorization_code" && grant != "refresh_token" {
		oauthError(w, "unsupported_grant_type")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	result := object{}
	replay := false
	errClient := errors.New("invalid client")
	err := a.db.Update(func(tx *bolt.Tx) error {
		c, err := a.client(tx, id)
		if err != nil || method != c.Method || (method != "none" && !secretMatches(secret, c.SecretHash)) {
			return errClient
		}
		b := tx.Bucket(clientsBucket)
		if grant == "authorization_code" {
			key := secretHash(f.Get("code"))
			p, ok := a.codes[key]
			verifier := f.Get("code_verifier")
			if !ok || now.After(p.Deadline) || p.Client != id || p.Redirect != f.Get("redirect_uri") || !verifierPattern.MatchString(verifier) || oauth2.S256ChallengeFromVerifier(verifier) != p.Challenge {
				return errGrant
			}
			delete(a.codes, key)
			c.ReadOnly, c.Scope, c.Used = p.ReadOnly, p.Scope, nil
			c.Subject = a.subject
		} else {
			token := f.Get("refresh_token")
			if c.Subject != a.subject || c.RefreshUntil <= now.Unix() {
				return errGrant
			}
			if !secretMatches(token, c.RefreshHash) {
				if slices.Contains(c.Used, secretHash(token)) {
					// Reuse of an already rotated credential invalidates that grant.
					c.RefreshHash, c.AccessHash, c.Used = "", "", nil
					c.RefreshUntil, c.AccessUntil = 0, 0
					replay = true
					return saveClient(b, id, c)
				}
				return errGrant
			}
			if scope := f.Get("scope"); scope != "" && scope != c.Scope {
				return errGrant
			}
			c.Used = append(c.Used, c.RefreshHash)
			if len(c.Used) > 256 {
				c.Used = c.Used[len(c.Used)-256:]
			}
		}
		access := "tqa_" + id + "." + rand.Text() + rand.Text()
		refresh := "tqr_" + rand.Text() + rand.Text()
		c.LastUsed = now.Unix()
		c.AccessHash, c.AccessUntil = secretHash(access), now.Add(time.Hour).Unix()
		c.RefreshHash, c.RefreshUntil = secretHash(refresh), now.Add(90*24*time.Hour).Unix()
		result = object{"access_token": access, "token_type": "Bearer", "expires_in": 3600, "scope": c.Scope, "refresh_token": refresh}
		return saveClient(b, id, c)
	})
	switch {
	case errors.Is(err, errClient):
		oauthError(w, "invalid_client")
	case replay || errors.Is(err, errGrant):
		oauthError(w, "invalid_grant")
	case err != nil:
		replyJSON(w, 503, object{"error": "temporarily_unavailable"})
	default:
		replyJSON(w, 200, result)
	}
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="ja"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>ChatGPT と連携 · traQ Bot</title>
<style>
*{box-sizing:border-box}body{background:#f0f6fc;color:#193552;font:16px/1.7 system-ui,sans-serif;margin:0}main{max-width:32rem;margin:6vh auto;padding:2rem;background:white;border:1px solid #d9e6f1;border-radius:18px}small{color:#0865c2;font-weight:bold}h1{font-size:1.45rem;margin:.4rem 0}label{display:block;margin:.6rem 0}input[type=password]{border:1px solid #a8bcd2;border-radius:8px;width:100%;padding:.8rem;font-size:1rem}button{font:inherit;font-weight:bold;border:0;border-radius:8px;padding:.6rem 1rem;background:#096bcd;color:white;cursor:pointer}button+button{background:#edf3fa;color:#264868}p[role=alert]{color:#a32a22}code{overflow-wrap:anywhere}footer{display:flex;gap:.6rem;margin-top:1.5rem}
</style><main><small>traQ Bot · MCP</small><h1>ChatGPT との接続を許可しますか？</h1>
<p>この Bot が閲覧できるチャンネル、DM、添付ファイルを ChatGPT から参照できます。ご自身で接続を開始した場合のみ承認してください。</p>
<form method="post" action="/oauth/approve">
<input type="hidden" name="request_id" value="{{.Nonce}}">
<label><input type="radio" name="access" value="read" checked> 読み取り専用</label>
{{if not .ReadOnly}}<label><input type="radio" name="access" value="write"> 読み書き（投稿、編集、削除などを含む）</label>{{end}}
<p>管理者が発行した使い切りコードを入力してください。Bot トークンや MCP 用キーは使用しません。</p>
{{if .Error}}<p role="alert">コードが違うか期限切れです。新しいコードを発行してください。</p>{{end}}
<label for="pair">接続コード（5分間有効）</label><input id="pair" type="password" name="pairing" required autocomplete="one-time-code" maxlength="100">
<footer><button type="submit">接続を許可</button><button type="submit" name="action" value="deny" formnovalidate>キャンセル</button></footer></form></main></html>`))
