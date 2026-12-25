package controller

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"

	"gopkg.in/yaml.v2"
)

// patroniRequest prepares a call that changes something in the local Patroni. In our image, Patroni
// accepts those only with its password, and from the address of a member, which localhost is not.
func patroniRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	url := "http://" + net.JoinHostPort(os.Getenv("POD_IP"), "8008") + path
	request, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")

	file := os.Getenv("PATRONICTL_CONFIG_FILE")
	if file == "" {
		return request, nil // Spilo sets no password
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var config struct {
		RestAPI struct {
			Authentication struct{ Username, Password string }
		}
	}
	if err := yaml.Unmarshal(text, &config); err != nil {
		return nil, err
	}
	if login := config.RestAPI.Authentication; login.Username != "" {
		request.SetBasicAuth(login.Username, login.Password)
	}
	return request, nil
}
