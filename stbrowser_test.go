package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAccount mimics account.smartthings.com: /tokens needs a session cookie (else it
// redirects to a login page), and /api/tokens needs the XSRF header the real page sends.
type fakeAccount struct {
	mu     sync.Mutex
	tokens []map[string]any
	n      int
	lapsed bool // the "Samsung" side of the sign-in has expired
}

func (f *fakeAccount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	signedIn := false
	if c, err := r.Cookie("sess"); err == nil && c.Value == "ok" {
		signedIn = true
	}
	switch {
	case r.URL.Path == "/login":
		// Signing in sets a persistent session, like "keep me signed in".
		http.SetCookie(w, &http.Cookie{Name: "sess", Value: "ok", Path: "/"}) // session-only, like SmartThings'

		fmt.Fprint(w, "<html><body>signed in</body></html>")
	case r.URL.Path == "/tokens":
		if !signedIn {
			http.Redirect(w, r, "/login-page", http.StatusFound)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "XSRF-TOKEN", Value: "x123", Path: "/"})
		fmt.Fprint(w, "<html><body>tokens</body></html>")
	case r.URL.Path == "/login-redirect":
		// The sign-in round trip: straight back when "Samsung" still knows us, else its login page.
		if signedIn && !f.lapsed {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		http.Redirect(w, r, "http://localhost:"+strings.Split(r.Host, ":")[1]+"/login-page", http.StatusFound)
	case r.URL.Path == "/":
		fmt.Fprint(w, "<html><body>home</body></html>")
	case r.URL.Path == "/login-page":
		fmt.Fprint(w, "<html><body>please log in</body></html>")
	case strings.HasPrefix(r.URL.Path, "/api/tokens"):
		if !signedIn {
			w.WriteHeader(401)
			return
		}
		if r.Method != "GET" && r.Header.Get("X-XSRF-TOKEN") != "x123" {
			w.WriteHeader(403)
			return
		}
		switch r.Method {
		case "GET":
			json.NewEncoder(w).Encode(f.tokens)
		case "POST":
			var body struct {
				DeviceID, DeviceName string
				Scope                []string
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.DeviceID == "" || len(body.Scope) != 2 {
				w.WriteHeader(400)
				return
			}
			f.n++
			tok := fmt.Sprintf("tok-%d", f.n)
			f.tokens = append(f.tokens, map[string]any{"authKey": fmt.Sprintf("k%d", f.n), "deviceName": body.DeviceName, "token": tok})
			json.NewEncoder(w).Encode(map[string]string{"accessToken": tok})
		case "DELETE":
			key := strings.TrimPrefix(r.URL.Path, "/api/tokens/")
			for i, t := range f.tokens {
				if t["authKey"] == key {
					f.tokens = append(f.tokens[:i], f.tokens[i+1:]...)
					break
				}
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func TestRenewPATWithChrome(t *testing.T) {
	bin := chromeBin
	if runtime.GOOS == "linux" { // CI
		bin = "/usr/bin/google-chrome"
	}
	if _, err := os.Stat(bin); err != nil || testing.Short() {
		t.Skip("needs Google Chrome")
	}
	f := &fakeAccount{tokens: []map[string]any{{"authKey": "mine", "deviceName": "Hometron"}}} // the person's own token
	srv := httptest.NewServer(f)
	defer srv.Close()
	profile, _ := os.MkdirTemp("", "hometron-st-")
	defer os.RemoveAll(profile) // best effort: Chrome may still be tidying up
	b := &stBrowser{bin: bin, profile: profile, base: srv.URL, headless: true}
	defer b.Quit()
	ctx := context.Background()

	// Nothing running: needs sign-in, and nothing gets started behind anyone's back.
	if _, err := b.Renew(ctx); !errors.Is(err, errNeedsSignIn) {
		t.Fatalf("no browser: %v", err)
	}
	if err := b.ShowSignIn(ctx); err != nil {
		t.Fatal(err)
	}
	// Pressing Sign in again reuses the tab instead of opening another.
	if err := b.ShowSignIn(ctx); err != nil {
		t.Fatal(err)
	}
	if n := accountTabs(t, b); n != 1 {
		t.Errorf("%d account tabs after two sign-in presses", n)
	}
	if s := b.SignInStep(ctx); s != "" {
		t.Errorf("step on the login page = %q", s)
	}
	if _, err := b.KeepAlive(ctx); !errors.Is(err, errNeedsSignIn) {
		t.Fatalf("before signing in: %v", err)
	}
	// "Sign in" in the running browser: a session-only cookie, like SmartThings'.
	c, err := b.connect(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	tab, _, _ := c.openPage(ctx, srv.URL+"/login", false)
	c.closeTab(tab)
	c.disconnect()
	if a, err := b.KeepAlive(ctx); err != nil || !a.Renewed {
		t.Fatalf("after signing in: %+v, %v", a, err)
	}
	if err := b.ShowSignIn(ctx); err != nil {
		t.Fatal(err)
	}
	s := b.SignInStep(ctx)
	for i := 0; i < 50 && s != stepTokens; i++ { // the tab list lags the navigation
		time.Sleep(100 * time.Millisecond)
		s = b.SignInStep(ctx)
	}
	if s != stepTokens {
		t.Errorf("step once signed in = %q", s)
	}
	// Samsung's side lapses: the session still works for now, but the round trip says so.
	f.mu.Lock()
	f.lapsed = true
	f.mu.Unlock()
	if a, err := b.KeepAlive(ctx); err != nil || a.Renewed || !strings.HasPrefix(a.Landed, "localhost:") {
		t.Fatalf("after the lapse: %+v, %v", a, err)
	}
	tok1, err := b.Renew(ctx)
	if err != nil || tok1 != "tok-1" {
		t.Fatalf("first renew = %q, %v", tok1, err)
	}
	tok2, err := b.Renew(ctx)
	if err != nil || tok2 != "tok-2" {
		t.Fatalf("second renew = %q, %v", tok2, err)
	}
	f.mu.Lock()
	var keys []string
	for _, tk := range f.tokens {
		keys = append(keys, tk["authKey"].(string))
	}
	f.mu.Unlock()
	// The person's own token stays; only hometron's previous one was deleted.
	if strings.Join(keys, ",") != "mine,k2" {
		t.Errorf("tokens left = %v", keys)
	}
}

// accountTabs counts the account tabs once every tab has left about:blank: Chrome's tab
// list lags a navigation, so counting right away can miss one.
func accountTabs(t *testing.T, b *stBrowser) int {
	c, err := b.connect(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.disconnect()
	for i := 0; ; i++ {
		pages, err := c.pages(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		n, blank := 0, false
		for _, p := range pages {
			if b.accountPage(p.URL) {
				n++
			}
			blank = blank || blankPage(p.URL)
		}
		if !blank || i == 50 {
			if n != 1 {
				t.Logf("tabs (sign-in tab %s): %+v", b.signTab, pages)
			}
			return n
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestPickSignTab(t *testing.T) {
	const acct = "https://account.smartthings.com/tokens"
	for name, tc := range map[string]struct {
		signTab string
		pages   []cdpPage
		want    string
	}{
		"no tabs":                     {"", nil, ""},
		"fresh Chrome":                {"", []cdpPage{{"a", "about:blank"}}, "a"},
		"tab with no URL yet":         {"", []cdpPage{{"a", ""}}, "a"},
		"last tab still loading":      {"b", []cdpPage{{"a", "about:blank"}, {"b", ""}}, "b"},
		"last tab beats another":      {"b", []cdpPage{{"a", acct}, {"b", acct}}, "b"},
		"account beats blank":         {"", []cdpPage{{"a", "about:blank"}, {"b", acct}}, "b"},
		"last tab went elsewhere":     {"a", []cdpPage{{"a", "https://example.com/"}, {"b", acct}}, "b"},
		"someone else's page is kept": {"", []cdpPage{{"a", "https://example.com/"}}, ""},
	} {
		b := &stBrowser{base: "https://account.smartthings.com", signTab: tc.signTab}
		if got := b.pickSignTab(tc.pages); got != tc.want {
			t.Errorf("%s: kept %q, want %q", name, got, tc.want)
		}
	}
}

func TestSignInStep(t *testing.T) {
	b := &stBrowser{base: "https://account.smartthings.com"}
	for u, want := range map[string]string{
		"https://account.samsung.com/iam/oauth2/authorize?x=1": stepSamsung,
		"https://account.smartthings.com/consent/agreement":    stepConsent,
		"https://account.smartthings.com/tokens":               stepTokens,
		"https://account.smartthings.com/login-redirect":       "",
		"about:blank": "",
	} {
		if got := b.step(u); got != want {
			t.Errorf("step(%q) = %q, want %q", u, got, want)
		}
	}
}
