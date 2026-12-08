// Package seed authenticates a digest-pinned import to a registry that uses
// the Distribution token protocol.
package seed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxTokenBytes = 64 << 10
	// A token lives for a minute. A new one for each half minute keeps a long
	// blob upload from starting with a token that is about to expire.
	tokenAge = 30 * time.Second
)

var challengeParameter = regexp.MustCompile(`([a-z_]+)="([^"\\]*)"`)

// Transport adds a bearer token for one repository to each request. It sends
// the password only to the token realm, and the token only to the registry.
// It follows no redirect.
type Transport struct {
	Base http.RoundTripper
	// Registry is the scheme and host of the destination.
	Registry url.URL
	// Repository is the only repository that the token is requested for.
	Repository         string
	Username, Password string
	// Realm overrides the token address when it is not on the registry host.
	// By default a realm on another host is refused, because the realm
	// receives the password.
	Realm string

	mu      sync.Mutex
	token   string
	fetched time.Time
	failure error
	now     func() time.Time
}

// Err returns why the last token request failed. The seed reports a transport
// failure without its cause, because the cause can hold an upload address.
// This cause holds neither an upload address nor a secret.
func (t *Transport) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failure
}

func (t *Transport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.Registry.Scheme || req.URL.Host != t.Registry.Host {
		return nil, errors.New("refusing to send a registry token to another host")
	}
	token, err := t.bearer(req.Context())
	if err != nil {
		return nil, err
	}
	authorized := req.Clone(req.Context())
	authorized.Header.Set("Authorization", "Bearer "+token)
	return t.Base.RoundTrip(authorized)
}

func (t *Transport) bearer(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && t.clock().Sub(t.fetched) < tokenAge {
		return t.token, nil
	}
	token, err := t.fetch(ctx)
	t.failure = err
	if err != nil {
		return "", err
	}
	t.token, t.fetched = token, t.clock()
	return token, nil
}

func (t *Transport) fetch(ctx context.Context) (string, error) {
	realm, service, err := t.challenge(ctx)
	if err != nil {
		return "", err
	}
	query := realm.Query()
	query.Set("service", service)
	query.Set("scope", "repository:"+t.Repository+":pull,push")
	realm.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", errors.New("could not construct the token request")
	}
	req.SetBasicAuth(t.Username, t.Password)
	raw, status, err := t.read(req)
	if err != nil {
		return "", err
	}
	if status == http.StatusUnauthorized {
		return "", errors.New("the registry refused the credential")
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("the registry token service answered HTTP %d", status)
	}
	var response struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", errors.New("the registry token response is not valid")
	}
	if response.Token == "" {
		response.Token = response.AccessToken
	}
	if err := t.requirePush(response.Token); err != nil {
		return "", err
	}
	return response.Token, nil
}

// requirePush reads the claims of a token that the registry will verify. It
// only turns a later HTTP 401 into a clear message.
func (t *Transport) requirePush(token string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || strings.ContainsAny(token, " \r\n") {
		return errors.New("the registry token response is not valid")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("the registry token response is not valid")
	}
	var claims struct {
		Access []struct {
			Type    string   `json:"type"`
			Name    string   `json:"name"`
			Actions []string `json:"actions"`
		} `json:"access"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return errors.New("the registry token response is not valid")
	}
	for _, grant := range claims.Access {
		if grant.Type == "repository" && grant.Name == t.Repository && slices.Contains(grant.Actions, "pull") && slices.Contains(grant.Actions, "push") {
			return nil
		}
	}
	return fmt.Errorf("the credential may not push to the repository %s", t.Repository)
}

func (t *Transport) challenge(ctx context.Context) (*url.URL, string, error) {
	probe := t.Registry
	probe.Path = "/v2/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.String(), nil)
	if err != nil {
		return nil, "", errors.New("could not construct the registry request")
	}
	resp, err := t.Base.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("the registry does not answer: %w", err)
	}
	defer resp.Body.Close()
	header := resp.Header.Get("WWW-Authenticate")
	scheme, parameters, _ := strings.Cut(header, " ")
	if resp.StatusCode != http.StatusUnauthorized || !strings.EqualFold(scheme, "Bearer") {
		return nil, "", fmt.Errorf("the registry does not ask for a bearer token (HTTP %d)", resp.StatusCode)
	}
	values := map[string]string{}
	for _, match := range challengeParameter.FindAllStringSubmatch(parameters, -1) {
		values[match[1]] = match[2]
	}
	address := values["realm"]
	if t.Realm != "" {
		address = t.Realm
	}
	realm, err := url.Parse(address)
	if err != nil || realm.Host == "" || realm.User != nil || realm.Fragment != "" || values["service"] == "" {
		return nil, "", errors.New("the registry sent an invalid token challenge")
	}
	if t.Realm == "" && (realm.Scheme != t.Registry.Scheme || realm.Host != t.Registry.Host) {
		return nil, "", fmt.Errorf("the registry names the token realm %s://%s on another host: pass it explicitly to trust it with the password", realm.Scheme, realm.Host)
	}
	if realm.Scheme != "https" && (realm.Scheme != "http" || t.Registry.Scheme != "http") {
		return nil, "", errors.New("the token realm must use https")
	}
	return realm, values["service"], nil
}

func (t *Transport) read(req *http.Request) ([]byte, int, error) {
	resp, err := t.Base.RoundTrip(req)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, 0, req.Context().Err()
		}
		// The error text can hold the URL; it never holds the password.
		return nil, 0, errors.New("the registry token service does not answer")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBytes+1))
	if err != nil || len(raw) > maxTokenBytes {
		return nil, 0, errors.New("the registry token response is not valid")
	}
	return raw, resp.StatusCode, nil
}
