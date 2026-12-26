// Package vault is a small client for HashiCorp Vault. It logs in with a token of a Kubernetes
// ServiceAccount, and has only the requests that Bestgres needs.
package vault

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	requestTimeout  = 10 * time.Second
	responseLimit   = 1 << 20
	maxErrorLength  = 300
	namespaceHeader = "X-Vault-Namespace"
	tokenHeader     = "X-Vault-Token"
)

// Error is a request that did not work. Its text has no secrets.
type Error struct {
	// Status is the HTTP status, or 0 if there was no answer
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// Unreachable tells whether Vault could not answer, so that nothing is known about what was asked for
func Unreachable(err error) bool {
	var failure *Error
	return errors.As(err, &failure) &&
		(failure.Status == 0 || failure.Status == http.StatusTooManyRequests || failure.Status >= http.StatusInternalServerError)
}

// Refused tells whether Vault did not accept the token, or does not allow it to do this
func Refused(err error) bool {
	var failure *Error
	return errors.As(err, &failure) && failure.Status == http.StatusForbidden
}

// Client talks to one Vault server
type Client struct {
	address, namespace, token string
	http                      *http.Client
}

// New creates a client that trusts only the CAs in this PEM file
func New(address, namespace string, ca []byte) (*Client, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("there is no CA certificate for Vault")
	}
	return &Client{address: strings.TrimRight(address, "/"), namespace: namespace, http: &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
			// Requests are minutes apart, and nobody closes the client
			DisableKeepAlives: true,
		},
		// A redirect would take the token to another server
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Login exchanges a token of a ServiceAccount for one of Vault. It returns a client that uses it, and how
// long it is valid.
func (c *Client) Login(ctx context.Context, mount, role, serviceAccountToken string) (*Client, time.Duration, error) {
	var answer struct {
		Auth struct {
			Token    string `json:"client_token"`
			Duration int64  `json:"lease_duration"`
		} `json:"auth"`
	}
	body := map[string]any{"role": role, "jwt": serviceAccountToken}
	if err := c.request(ctx, http.MethodPost, "auth/"+mount+"/login", body, &answer); err != nil {
		return nil, 0, fmt.Errorf("logging in to Vault: %w", err)
	}
	if answer.Auth.Token == "" {
		return nil, 0, errors.New("logging in to Vault: the answer has no token")
	}
	loggedIn := *c
	loggedIn.token = answer.Auth.Token
	return &loggedIn, time.Duration(answer.Auth.Duration) * time.Second, nil
}

// ReadSecret returns the fields of a secret in a key-value engine of version 1 or 2. Fields that are not
// text are left out.
func (c *Client) ReadSecret(ctx context.Context, mount, path string, version int32) (map[string]string, error) {
	raw := map[string]any{}
	var err error
	if version == 1 {
		err = c.request(ctx, http.MethodGet, mount+"/"+path, nil, &struct {
			Data *map[string]any `json:"data"`
		}{&raw})
	} else {
		var answer struct {
			Data struct {
				Data map[string]any `json:"data"`
			} `json:"data"`
		}
		err = c.request(ctx, http.MethodGet, mount+"/data/"+path, nil, &answer)
		raw = answer.Data.Data
	}
	var failure *Error
	if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
		return nil, &Error{Status: failure.Status, Message: fmt.Sprintf("Vault has no secret %s in %s", path, mount)}
	} else if err != nil {
		return nil, fmt.Errorf("reading %s/%s from Vault: %w", mount, path, err)
	}
	fields := map[string]string{}
	for name, value := range raw {
		if text, ok := value.(string); ok {
			fields[name] = text
		}
	}
	return fields, nil
}

// SignCertificate has a role of a PKI engine sign a certificate request. It returns the certificate and
// the ones of its CAs, all as PEM.
func (c *Client) SignCertificate(ctx context.Context, mount, role string, request []byte, commonName string, names []string) (certificate, cas []byte, err error) {
	var answer struct {
		Data struct {
			Certificate string   `json:"certificate"`
			Issuer      string   `json:"issuing_ca"`
			Chain       []string `json:"ca_chain"`
		} `json:"data"`
	}
	if err := c.request(ctx, http.MethodPost, mount+"/sign/"+role, map[string]any{
		"csr": string(request), "common_name": commonName, "alt_names": strings.Join(names, ","), "format": "pem",
	}, &answer); err != nil {
		return nil, nil, fmt.Errorf("getting a certificate from Vault: %w", err)
	}
	chain := strings.Join(append([]string{answer.Data.Issuer}, answer.Data.Chain...), "\n")
	return []byte(answer.Data.Certificate), []byte(chain), nil
}

// DatabaseConnection is how the database engine of Vault connects to PostgreSQL
type DatabaseConnection struct {
	Mount, Name, URL, Username, Password string
	// CA is for the certificate of PostgreSQL
	CA           string
	AllowedRoles []string
}

// WriteDatabaseConnection creates or changes a connection of the database engine. Vault logs in to
// PostgreSQL before it saves the connection.
func (c *Client) WriteDatabaseConnection(ctx context.Context, connection DatabaseConnection) error {
	err := c.request(ctx, http.MethodPost, connection.Mount+"/config/"+connection.Name, map[string]any{
		"plugin_name": "postgresql-database-plugin", "connection_url": connection.URL, "tls_ca": connection.CA,
		"username": connection.Username, "password": connection.Password, "allowed_roles": connection.AllowedRoles,
		// Vault then sends PostgreSQL hashes of the passwords it creates, so that no log can have them
		"password_authentication": "scram-sha-256",
	}, nil)
	if err != nil {
		return fmt.Errorf("writing %s/config/%s to Vault: %w", connection.Mount, connection.Name, hide(err, connection.Password))
	}
	return nil
}

// hide makes sure that an error does not repeat a password that was in the request
func hide(err error, password string) error {
	var failure *Error
	if errors.As(err, &failure) && password != "" {
		return &Error{Status: failure.Status, Message: strings.ReplaceAll(failure.Message, password, "***")}
	}
	return err
}

func (c *Client) request(ctx context.Context, method, path string, body, answer any) error {
	content := io.Reader(nil)
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.address+"/v1/"+path, content)
	if err != nil {
		return err
	}
	request.Header.Set("X-Vault-Request", "true")
	if c.token != "" {
		request.Header.Set(tokenHeader, c.token)
	}
	if c.namespace != "" {
		request.Header.Set(namespaceHeader, c.namespace)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return &Error{Message: "Vault does not answer: " + clean(err.Error())}
	}
	defer response.Body.Close()
	received, err := io.ReadAll(io.LimitReader(response.Body, responseLimit))
	if err != nil {
		return &Error{Message: "Vault does not answer: " + clean(err.Error())}
	}
	if response.StatusCode >= 300 {
		return &Error{Status: response.StatusCode, Message: explain(response.StatusCode, received)}
	}
	if answer == nil {
		return nil
	}
	// The error of the decoder could quote the answer
	if json.Unmarshal(received, answer) != nil {
		return &Error{Status: http.StatusBadGateway, Message: "the answer is not from Vault"}
	}
	return nil
}

// explain returns the reasons that Vault gives. It shows nothing else of an answer, because the server may
// be something else.
func explain(status int, body []byte) string {
	if status < 400 {
		return "Vault redirects to another server. Use the address of the active one"
	}
	var answer struct {
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(body, &answer)
	if reason := clean(strings.Join(answer.Errors, "; ")); reason != "" {
		return fmt.Sprintf("%s (status %d)", reason, status)
	}
	return fmt.Sprintf("Vault answers with status %d", status)
}

// clean makes a text fit into one line of a status
func clean(text string) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if runes := []rune(text); len(runes) > maxErrorLength {
		return string(runes[:maxErrorLength]) + "..."
	}
	return text
}
