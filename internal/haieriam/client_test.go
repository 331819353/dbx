package haieriam

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(host string) Config {
	return Config{
		Host: host, ClientID: "example-client", ClientSecret: "example-secret",
		RedirectURI: "https://rulehub.example/api/v1/admin/auth/callback", AccountPath: "userName",
	}
}

func testClient(t *testing.T, host string) *Client {
	t.Helper()
	client, err := New(testConfig(host))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestAuthorizationURLAndConfig(t *testing.T) {
	cfg := testConfig("https://IAM.EXAMPLE.:443/")
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(client.AuthorizationURL("state & proof"))
	if err != nil {
		t.Fatal(err)
	}
	params := u.Query()
	if u.Scheme != "https" || u.Host != "iam.example" || u.Path != "/oauth/authorize" ||
		params.Get("client_id") != cfg.ClientID || params.Get("redirect_uri") != cfg.RedirectURI ||
		params.Get("response_type") != "code" || params.Get("scope") != "read" || params.Get("state") != "state & proof" ||
		len(params) != 5 || strings.Contains(u.String(), cfg.ClientSecret) {
		t.Fatalf("unexpected authorization parameters: %s", u)
	}
	if client.AccountURL() != "https://iam.example/api/oauth/account/info" {
		t.Fatal("account endpoint does not match the verified protocol")
	}
	cfg.Host, cfg.RedirectURI = "http://[::1]:8443", "http://127.0.0.1:8080/callback"
	if _, err := New(cfg); err != nil {
		t.Fatalf("loopback-only fixture config: %v", err)
	}
	for _, host := range []string{
		"http://iam.example", "http://localhost", "https://.", "https://iam.example/foo", "https://iam.example?test=1",
		"https://example-secret@iam.example", "https://iam.example:99999",
	} {
		cfg := testConfig(host)
		if _, err := New(cfg); err == nil || strings.Contains(err.Error(), cfg.ClientSecret) {
			t.Errorf("invalid host was accepted or returned unsafe diagnostics: %v", err)
		}
	}
	for _, callback := range []string{"http://192.168.1.20:8359/callback", "http://10.0.0.5:8359/callback"} {
		cfg := testConfig("https://iam.example")
		cfg.RedirectURI = callback
		if _, err := New(cfg); err != nil {
			t.Errorf("rejected intranet callback %q: %v", callback, err)
		}
	}
	for _, callback := range []string{"http://8.8.8.8/callback", "http://[fd00::1]/callback", "http://[::1]/callback", "http://localhost/callback", "http://rulehub.example/callback", "//rulehub.example/callback"} {
		cfg := testConfig("https://iam.example")
		cfg.RedirectURI = callback
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted unapproved browser callback %q", callback)
		}
	}
	cfg = testConfig("https://iam.example")
	cfg.AccountPath = "$.data.userName"
	if _, err := New(cfg); err == nil {
		t.Error("account path must be relative to data")
	}
}

func TestExchangeAndVerifyReportedAccount(t *testing.T) {
	const nativeToken = "native-user-token"
	var accountRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Error("request does not accept JSON")
		}
		switch r.URL.Path {
		case exchangeEndpoint:
			var body map[string]string
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
				r.Header.Get("Application-Key") != "example-client" || json.NewDecoder(r.Body).Decode(&body) != nil ||
				body["client_id"] != "example-client" || body["client_secret"] != "example-secret" ||
				body["code"] != "browser-code" || len(body) != 3 {
				t.Error("token exchange did not follow the provider HTTP contract")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"resultCode":0,"data":{"access_token":"native-user-token","expires_in":60}}`)
		case accountEndpoint:
			accountRequests.Add(1)
			if r.Method != http.MethodGet || r.Header.Get("Access-Token") != nativeToken || r.Header.Get("Authorization") != "" {
				t.Error("native account verification request did not use Access-Token")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"resultCode":"0","data":{"identity":{"userName":"00123"},"userName":"wrong","account":"other-id"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg := testConfig(server.URL)
	cfg.AccountPath = "identity.userName"
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	grant, err := client.Exchange(context.Background(), "browser-code")
	if err != nil {
		t.Fatal(err)
	}
	if grant.Token != nativeToken || grant.Account != "00123" || grant.ExpiresAt.Before(before.Add(time.Minute)) ||
		grant.ExpiresAt.After(time.Now().Add(time.Minute)) {
		t.Fatal("grant did not match the verified provider reply")
	}
	if err := client.Verify(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	mismatch := grant
	mismatch.Account = "different-user"
	if err := client.Verify(context.Background(), mismatch); !errors.Is(err, ErrRejected) {
		t.Errorf("grant from a different account: %v", err)
	}
	grant.ExpiresAt = time.Now()
	if err := client.Verify(context.Background(), grant); !errors.Is(err, ErrRejected) {
		t.Errorf("expired grant: %v", err)
	}
	if accountRequests.Load() != 3 {
		t.Error("unexpected IAM account activity")
	}
}

func TestOptionalAndDeclaredExpiry(t *testing.T) {
	for _, test := range []struct {
		name, response string
		want           time.Duration
		wantErr        error
	}{
		{"missing expiry fallback", `{"accessToken":"user-token"}`, 5 * time.Minute, nil},
		{"declared string expiry", `{"code":"0","data":{"token":"user-token","expires_in":"42"}}`, 42 * time.Second, nil},
		{"outer expiry", `{"resultCode":0,"data":{"access_token":"user-token"},"expires_in":56}`, 56 * time.Second, nil},
		{"already expired", `{"access_token":"user-token","expires_in":0}`, 0, ErrRejected},
		{"malformed expiry", `{"access_token":"user-token","expires_in":"nan"}`, 0, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == exchangeEndpoint {
					io.WriteString(w, test.response)
					return
				}
				io.WriteString(w, `{"userName":123}`)
			}))
			defer server.Close()
			client := testClient(t, server.URL)
			before := time.Now()
			grant, err := client.Exchange(context.Background(), "browser-code")
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Exchange = %v, want %v", err, test.wantErr)
			}
			if test.wantErr == nil && (grant.Account != "123" || grant.ExpiresAt.Before(before.Add(test.want)) ||
				grant.ExpiresAt.After(time.Now().Add(test.want))) {
				t.Error("grant identity or expiry differs from the provider contract")
			}
		})
	}
}

func TestRejectRedirectAndBoundProviderFailures(t *testing.T) {
	const bodySecret = "native-sensitive-response example-secret browser-code"
	var escaped atomic.Bool
	for _, test := range []struct {
		name       string
		status     int
		path, body string
		want       error
	}{
		{"provider denial", 200, exchangeEndpoint, `{"resultCode":202,"resultMsg":"` + bodySecret + `"}`, ErrRejected},
		{"http auth denial", 401, accountEndpoint, bodySecret, ErrRejected},
		{"invalid account response", 200, accountEndpoint, `{"data":{"account":"` + bodySecret + `"}}`, ErrUnavailable},
		{"upstream failure", 503, exchangeEndpoint, bodySecret, ErrUnavailable},
		{"exchange redirect", 307, exchangeEndpoint, "", ErrUnavailable},
		{"account redirect", 307, accountEndpoint, "", ErrUnavailable},
		{"over-limit reply", 200, exchangeEndpoint, `{"access_token":"` + strings.Repeat("x", maxResponseSize) + `"}`, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					escaped.Store(true)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if r.URL.Path == test.path {
					if test.status == 307 {
						w.Header().Set("Location", "/other")
					}
					w.WriteHeader(test.status)
					io.WriteString(w, test.body)
					return
				}
				io.WriteString(w, `{"access_token":"native-sensitive-response"}`)
			}))
			defer server.Close()
			client := testClient(t, server.URL)
			grant, err := client.Exchange(context.Background(), "browser-code")
			if grant != (Grant{}) || !errors.Is(err, test.want) {
				t.Errorf("unexpected outcome, want %v got %v", test.want, err)
			}
			for _, secret := range strings.Fields(bodySecret) {
				if err != nil && strings.Contains(err.Error(), secret) {
					t.Error("provider diagnostics exposed sensitive data")
				}
			}
		})
	}
	if escaped.Load() {
		t.Error("followed provider redirect")
	}
}
