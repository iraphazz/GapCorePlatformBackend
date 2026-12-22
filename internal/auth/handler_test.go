package auth

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

const origin = "http://localhost:5173"

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	svc, _ := newTestService(nil)
	if _, err := svc.CreatePasswordUser(context.Background(), testCompany, RoleSeller, "davi@gapcore.com", "Davi", "s3nha-forte"); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(svc, slog.New(slog.NewTextHandler(io.Discard, nil)), HandlerConfig{})
	mux := http.NewServeMux()
	h.Routes(mux)
	srv := httptest.NewServer(httpx.Chain(mux, httpx.SameOrigin([]string{origin})))
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, c *http.Client, url, body string, withOrigin bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if withOrigin {
		req.Header.Set("Origin", origin)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func jar(t *testing.T) *http.Client {
	j, _ := newCookieJar()
	return &http.Client{Jar: j}
}

func TestHTTPLoginMeLogout(t *testing.T) {
	srv := newTestServer(t)
	c := jar(t)

	res, _ := c.Get(srv.URL + "/api/auth/me")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me before login: %d", res.StatusCode)
	}

	res = post(t, c, srv.URL+"/api/auth/login", `{"email":"davi@gapcore.com","password":"errada","remember":true}`, true)
	var e struct{ Error httpx.Error }
	json.NewDecoder(res.Body).Decode(&e)
	if res.StatusCode != http.StatusUnauthorized || e.Error.Code != "invalid_credentials" || e.Error.Field != "password" {
		t.Fatalf("bad login: %d %+v", res.StatusCode, e)
	}

	res = post(t, c, srv.URL+"/api/auth/login", `{"email":"davi@gapcore.com","password":"s3nha-forte","remember":true}`, true)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", res.StatusCode)
	}
	cookie := res.Header.Get("Set-Cookie")
	if !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Lax") {
		t.Fatalf("cookie flags missing: %s", cookie)
	}

	res, _ = c.Get(srv.URL + "/api/auth/me")
	var me struct {
		User    userDTO
		Company companyDTO
		Modules []string
	}
	json.NewDecoder(res.Body).Decode(&me)
	if res.StatusCode != http.StatusOK || me.User.Email != "davi@gapcore.com" || me.User.Provider != MethodPassword ||
		me.User.Role != RoleSeller || me.Company.ID != testCompany || len(me.Modules) != 1 || me.Modules[0] != ModuleCRM {
		t.Fatalf("me: %d %+v", res.StatusCode, me)
	}

	res = post(t, c, srv.URL+"/api/auth/logout", ``, true)
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	res, _ = c.Get(srv.URL + "/api/auth/me")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me after logout: %d", res.StatusCode)
	}
}

func TestHTTPRejectsCrossOriginPost(t *testing.T) {
	srv := newTestServer(t)
	res := post(t, http.DefaultClient, srv.URL+"/api/auth/login", `{"email":"davi@gapcore.com","password":"s3nha-forte"}`, false)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without Origin, got %d", res.StatusCode)
	}
}

func TestHTTPRejectsUnknownFields(t *testing.T) {
	srv := newTestServer(t)
	res := post(t, http.DefaultClient, srv.URL+"/api/auth/login", `{"email":"davi@gapcore.com","password":"x","admin":true}`, true)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", res.StatusCode)
	}
}

func TestHTTPRateLimitsPerAccount(t *testing.T) {
	srv := newTestServer(t)
	var last int
	for range 8 {
		res := post(t, http.DefaultClient, srv.URL+"/api/auth/login", `{"email":"davi@gapcore.com","password":"errada"}`, true)
		last = res.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after repeated failures, got %d", last)
	}
}
