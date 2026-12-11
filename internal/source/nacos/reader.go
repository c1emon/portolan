// Package nacos reads one configuration from the Nacos v3 Client API.
package nacos

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/c1emon/portolan/internal/config"
)

const (
	maxLoginResponse  = 64 << 10
	maxConfigResponse = 8 << 20
)

// Reader owns the login session for a single sequential polling loop.
type Reader struct {
	client              *http.Client
	loginURL, configURL string
	username, password  string
	token               string
	expires             time.Time
}

// NewReader validates local settings. Remote authentication happens during Read.
func NewReader(baseURL, namespaceID, groupName, dataID, username, password string) (*Reader, error) {
	if !config.SafeURL(baseURL) || strings.ContainsAny(baseURL, "?#") {
		return nil, errors.New("invalid Nacos server URL: HTTPS required except on loopback")
	}
	if strings.TrimSpace(namespaceID) == "" || strings.TrimSpace(groupName) == "" || strings.TrimSpace(dataID) == "" {
		return nil, errors.New("Nacos namespaceId, groupName and dataId are required")
	}
	if username == "" || password == "" {
		return nil, errors.New("Nacos username and password are required")
	}
	baseURL = strings.TrimRight(baseURL, "/")
	query := url.Values{"namespaceId": {namespaceID}, "groupName": {groupName}, "dataId": {dataID}}
	return &Reader{
		client:    config.HTTP(),
		loginURL:  baseURL + "/v3/auth/user/login",
		configURL: baseURL + "/v3/client/cs/config?" + query.Encode(),
		username:  username, password: password,
	}, nil
}

// Read returns the exact content of a successful remote query, including an empty string.
func (r *Reader) Read(ctx context.Context) (string, error) {
	if r.token == "" || !time.Now().Before(r.expires) {
		if err := r.login(ctx); err != nil {
			return "", fmt.Errorf("Nacos login: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.configURL, nil)
	if err != nil {
		return "", errors.New("invalid Nacos read request")
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	var response struct {
		Code *int
		Data json.RawMessage
	}
	if err := r.execute(req, maxConfigResponse, &response); err != nil {
		return "", fmt.Errorf("Nacos read: %w", err)
	}
	if response.Code == nil {
		return "", errors.New("Nacos read: missing response code")
	}
	if *response.Code != 0 {
		r.invalidateIfAuthFailure(*response.Code)
		return "", fmt.Errorf("Nacos read: API code %d", *response.Code)
	}
	var data struct {
		Content    json.RawMessage
		Success    *bool
		ResultCode *int
		ErrorCode  *int
	}
	if err := json.Unmarshal(response.Data, &data); err != nil {
		return "", errors.New("Nacos read: expected configuration object")
	}
	if data.ResultCode != nil {
		r.invalidateIfAuthFailure(*data.ResultCode)
	}
	if data.ErrorCode != nil && *data.ErrorCode != 0 {
		r.invalidateIfAuthFailure(*data.ErrorCode)
		return "", fmt.Errorf("Nacos read: configuration error %d", *data.ErrorCode)
	}
	if data.ResultCode != nil && *data.ResultCode != http.StatusOK {
		return "", fmt.Errorf("Nacos read: configuration result %d", *data.ResultCode)
	}
	if data.Success != nil && !*data.Success {
		return "", errors.New("Nacos read: configuration query unsuccessful")
	}
	if len(data.Content) == 0 || bytes.Equal(data.Content, []byte("null")) {
		return "", errors.New("Nacos read: missing configuration content")
	}
	if data.Content[0] != '"' {
		return "", errors.New("Nacos read: expected configuration object with string content")
	}
	// Preserve the distinction between a real replacement character and a malformed escape.
	content, err := jsontext.AppendUnquote(nil, data.Content)
	if err != nil {
		return "", errors.New("Nacos read: invalid Unicode escape in configuration content")
	}
	return string(content), nil
}

func (r *Reader) login(ctx context.Context) error {
	form := url.Values{"username": {r.username}, "password": {r.password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.loginURL, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("invalid login request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var response struct {
		AccessToken string
		TokenTTL    int64
		Code        *int
	}
	start := time.Now()
	if err := r.execute(req, maxLoginResponse, &response); err != nil {
		return err
	}
	if response.Code != nil && *response.Code != 0 {
		return fmt.Errorf("API code %d", *response.Code)
	}
	if response.AccessToken == "" || strings.IndexFunc(response.AccessToken, func(c rune) bool { return c <= ' ' || c >= 127 }) >= 0 {
		return errors.New("invalid access token in response")
	}
	if response.TokenTTL <= 0 || response.TokenTTL > math.MaxInt64/int64(time.Second) {
		return errors.New("invalid token lifetime in response")
	}
	r.token = response.AccessToken
	r.expires = start.Add(time.Duration(response.TokenTTL) * time.Second)
	return nil
}

// 10001 is the Nacos v3 authentication/authorization failure code.
func (r *Reader) invalidateIfAuthFailure(code int) {
	if code == http.StatusUnauthorized || code == http.StatusForbidden || code == 10001 {
		r.token = ""
	}
}

func (r *Reader) execute(req *http.Request, limit int64, dest any) error {
	resp, err := r.client.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		r.invalidateIfAuthFailure(resp.StatusCode)
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return fmt.Errorf("response exceeds %d bytes", limit)
	}
	if err != nil {
		return responseError(err)
	}
	if !utf8.Valid(body) {
		return errors.New("invalid UTF-8 in JSON response")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dest); err != nil {
		return responseError(err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		if err != nil {
			return responseError(err)
		}
		return errors.New("unexpected additional JSON response")
	}
	if err := config.CheckUniqueJSONKeys(body); err != nil {
		return errors.New("ambiguous JSON response: duplicate field")
	}
	return nil
}

func responseError(err error) error {
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, context.Canceled) {
		return transportError(err)
	}
	return errors.New("invalid or incomplete JSON response")
}

// Transport errors may include the full URL or proxy responses. Expose only the category.
func transportError(err error) error {
	var cert *tls.CertificateVerificationError
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &network) && network.Timeout():
		return context.DeadlineExceeded
	case errors.As(err, &cert):
		return errors.New("TLS certificate verification failed")
	default:
		return errors.New("connection failed")
	}
}
