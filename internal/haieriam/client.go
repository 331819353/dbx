// 本套件取自 rule-hub 的 internal/haieriam，兩個系統共用同一個 IAM 應用，協定行為須保持一致。
// New 建立並驗證設定；AuthorizationURL 產生登入跳轉網址；Exchange 以授權碼換取 token 並核實帳號。
package haieriam

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	accountEndpoint    = "/api/oauth/account/info"
	exchangeEndpoint   = "/api/oauth/token/code"
	requestTimeout     = 5 * time.Second
	unreportedLifetime = 5 * time.Minute
	maxResponseSize    = 256 << 10
)

var (
	ErrRejected    = errors.New("Haier IAM rejected the authorization")
	ErrUnavailable = errors.New("Haier IAM could not verify the authorization")
	accountPath    = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*(\.[A-Za-z_][A-Za-z_0-9]*)*$`)
)

type Config struct {
	Host         string
	ClientID     string
	ClientSecret string
	RedirectURI  string
	AccountPath  string
}

type Grant struct {
	Token       string
	Account     string
	DisplayName string
	ExpiresAt   time.Time
}

type Client struct {
	origin       string
	clientID     string
	clientSecret string
	redirectURI  url.URL
	accountPath  []string
	httpClient   *http.Client
}

func New(config Config) (*Client, error) {
	host, err := parseURL(config.Host, false)
	if err != nil || (host.Path != "" && host.Path != "/") {
		return nil, errors.New("invalid Haier IAM host")
	}
	callback, err := parseURL(config.RedirectURI, true)
	if err != nil {
		return nil, errors.New("invalid Haier IAM redirect URI")
	}
	clientID := strings.TrimSpace(config.ClientID)
	secret := strings.TrimSpace(config.ClientSecret)
	if !validValue(clientID, 4096) || !validValue(secret, 4096) {
		return nil, errors.New("invalid Haier IAM client credentials")
	}
	path := strings.TrimSpace(config.AccountPath)
	if len(path) > 256 || !accountPath.MatchString(path) {
		return nil, errors.New("invalid Haier IAM account field path")
	}
	return &Client{
		origin:       canonicalOrigin(host),
		clientID:     clientID,
		clientSecret: secret,
		redirectURI:  *callback,
		accountPath:  strings.Split(path, "."),
		httpClient: &http.Client{
			Timeout: requestTimeout,
			Transport: &http.Transport{
				TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
				ForceAttemptHTTP2:      true,
				MaxResponseHeaderBytes: 64 << 10,
				MaxIdleConnsPerHost:    2,
				IdleConnTimeout:        30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func parseURL(value string, callback bool) (*url.URL, error) {
	value = strings.TrimSpace(value)
	u, err := url.Parse(value)
	if err != nil || strings.TrimSuffix(u.Hostname(), ".") == "" || u.User != nil ||
		strings.ContainsAny(value, "?#") || strings.HasSuffix(u.Host, ":") {
		return nil, ErrUnavailable
	}
	ip, ipErr := netip.ParseAddr(u.Hostname())
	if ipErr == nil && ip.Zone() != "" {
		return nil, ErrUnavailable
	}
	switch u.Scheme {
	case "https":
	case "http":
		// IAM 本身只允許在本機以 HTTP 測試。回調另外允許內網 IPv4，供沒有網域與憑證的內網部署使用；
		// 公網位址與主機名稱仍須使用 HTTPS，避免授權碼經公網明文傳輸。
		if ipErr != nil || callback && (!ip.Is4() || !ip.IsLoopback() && !ip.IsPrivate()) || !callback && !ip.IsLoopback() {
			return nil, ErrUnavailable
		}
	default:
		return nil, ErrUnavailable
	}
	if port := u.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, ErrUnavailable
		}
	}
	return u, nil
}

func canonicalOrigin(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	}
	if port := u.Port(); port != "" {
		number, _ := strconv.Atoi(port)
		if !(u.Scheme == "https" && number == 443 || u.Scheme == "http" && number == 80) {
			return u.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(number))
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host
}

func (c *Client) CallbackURL() url.URL { return c.redirectURI }

func (c *Client) AuthorizationURL(state string) string {
	params := url.Values{
		"client_id":     {c.clientID},
		"redirect_uri":  {c.redirectURI.String()},
		"response_type": {"code"},
		"scope":         {"read"},
		"state":         {state},
	}
	return c.origin + "/oauth/authorize?" + params.Encode()
}

func (c *Client) AccountURL() string {
	return c.origin + accountEndpoint
}

func (c *Client) Exchange(ctx context.Context, code string) (Grant, error) {
	if !validValue(code, 4096) {
		return Grant{}, ErrRejected
	}
	started := time.Now()
	input, err := json.Marshal(map[string]string{
		"client_id": c.clientID, "client_secret": c.clientSecret, "code": code,
	})
	if err != nil {
		return Grant{}, ErrUnavailable
	}
	payload, err := c.request(ctx, http.MethodPost, c.origin+exchangeEndpoint, input, http.Header{
		"Application-Key": {c.clientID}, "Content-Type": {"application/json"},
	})
	if err != nil {
		return Grant{}, err
	}
	var response struct {
		AccessToken      string          `json:"access_token"`
		CamelAccessToken string          `json:"accessToken"`
		Token            string          `json:"token"`
		ExpiresIn        json.RawMessage `json:"expires_in"`
	}
	if err := json.Unmarshal(payload.data, &response); err != nil {
		return Grant{}, ErrUnavailable
	}
	token := response.AccessToken
	if token == "" {
		token = response.CamelAccessToken
	}
	if token == "" {
		token = response.Token
	}
	if !validValue(token, 16<<10) {
		return Grant{}, ErrUnavailable
	}
	expiry := response.ExpiresIn
	if !present(expiry) {
		expiry = payload.expiresIn
	}
	lifetime, err := tokenLifetime(expiry)
	if err != nil {
		return Grant{}, err
	}
	account, displayName, err := c.account(ctx, token)
	if err != nil {
		return Grant{}, err
	}
	expiresAt := started.Add(lifetime)
	if !time.Now().Before(expiresAt) {
		return Grant{}, ErrRejected
	}
	return Grant{Token: token, Account: account, DisplayName: displayName, ExpiresAt: expiresAt}, nil
}

func tokenLifetime(raw json.RawMessage) (time.Duration, error) {
	if !present(raw) {
		return unreportedLifetime, nil
	}
	value := string(raw)
	if raw[0] == '"' && json.Unmarshal(raw, &value) != nil {
		return 0, ErrUnavailable
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds > math.MaxInt64/int64(time.Second) {
		return 0, ErrUnavailable
	}
	if seconds <= 0 {
		return 0, ErrRejected
	}
	return time.Duration(seconds) * time.Second, nil
}

func (c *Client) Verify(ctx context.Context, grant Grant) error {
	if !validValue(grant.Token, 16<<10) || !validValue(grant.Account, 256) || !time.Now().Before(grant.ExpiresAt) {
		return ErrRejected
	}
	account, _, err := c.account(ctx, grant.Token)
	if err != nil {
		return err
	}
	if account != grant.Account || !time.Now().Before(grant.ExpiresAt) {
		return ErrRejected
	}
	return nil
}

func (c *Client) account(ctx context.Context, token string) (string, string, error) {
	payload, err := c.request(ctx, http.MethodGet, c.AccountURL(), nil, http.Header{"Access-Token": {token}})
	if err != nil {
		return "", "", err
	}
	value := payload.data
	for _, key := range c.accountPath {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(value, &object); err != nil {
			return "", "", ErrUnavailable
		}
		value = object[key]
	}
	var account string
	if err := json.Unmarshal(value, &account); err != nil {
		number, err := strconv.ParseInt(string(value), 10, 64)
		if err != nil {
			return "", "", ErrUnavailable
		}
		account = strconv.FormatInt(number, 10)
	}
	account = strings.TrimSpace(account)
	if !validValue(account, 256) {
		return "", "", ErrUnavailable
	}
	var profile struct {
		NickName string `json:"nickName"`
	}
	_ = json.Unmarshal(payload.data, &profile)
	name := strings.TrimSpace(profile.NickName)
	if !validValue(name, 480) || utf8.RuneCountInString(name) > 120 || strings.ContainsAny(name, "\u2028\u2029") {
		name = ""
	}
	return account, name, nil
}

func validValue(value string, limit int) bool {
	return value != "" && len(value) <= limit && value == strings.TrimSpace(value) &&
		utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

type responsePayload struct {
	data      json.RawMessage
	expiresIn json.RawMessage
}

func (c *Client) request(ctx context.Context, method, endpoint string, input []byte, headers http.Header) (responsePayload, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(input))
	if err != nil {
		return responsePayload{}, ErrUnavailable
	}
	req.Header = headers
	req.Header.Set("Accept", "application/json")
	res, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return responsePayload{}, ctx.Err()
		}
		return responsePayload{}, ErrUnavailable
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return responsePayload{}, ErrRejected
	case res.StatusCode < 200 || res.StatusCode >= 300:
		return responsePayload{}, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize+1))
	if err != nil || len(data) > maxResponseSize {
		return responsePayload{}, ErrUnavailable
	}
	var envelope struct {
		ResultCode json.RawMessage `json:"resultCode"`
		Code       json.RawMessage `json:"code"`
		Data       json.RawMessage `json:"data"`
		ExpiresIn  json.RawMessage `json:"expires_in"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return responsePayload{}, ErrUnavailable
	}
	code := envelope.ResultCode
	if !present(code) {
		code = envelope.Code
	}
	if present(code) && string(code) != "0" && string(code) != `"0"` {
		return responsePayload{}, ErrRejected
	}
	if present(envelope.Data) {
		data = envelope.Data
	}
	return responsePayload{data: data, expiresIn: envelope.ExpiresIn}, nil
}
