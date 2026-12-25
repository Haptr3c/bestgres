package controller

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestPatroniRequestLogsIn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "patroni.yaml")
	config := "scope: db\nrestapi:\n  listen: ':8008'\n  authentication: {username: patroni, password: secret}\n"
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POD_IP", "fd00::5")

	t.Setenv("PATRONICTL_CONFIG_FILE", file)
	request, err := patroniRequest(context.Background(), http.MethodPatch, "/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	if user, password, _ := request.BasicAuth(); user != "patroni" || password != "secret" {
		t.Errorf("wrong login %q %q", user, password)
	}
	if request.URL.String() != "http://[fd00::5]:8008/config" {
		t.Errorf("wrong address %s", request.URL)
	}

	t.Setenv("PATRONICTL_CONFIG_FILE", "")
	request, err = patroniRequest(context.Background(), http.MethodPatch, "/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := request.BasicAuth(); ok {
		t.Error("a login without a password in the configuration")
	}
}
