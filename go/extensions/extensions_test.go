package extensions

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"

	"gopkg.in/yaml.v2"
)

func mountImage(t *testing.T, root, name string, libraries ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, name, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, library := range libraries {
		if err := os.WriteFile(filepath.Join(root, name, "lib", library), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func parametersFor(t *testing.T, config, root string, specs ...bestgresv1.ExtensionSpec) map[string]string {
	t.Helper()
	env, err := Env(specs)
	if err != nil {
		t.Fatal(err)
	}
	result, err := AddConfiguration(config, env, root)
	if err != nil {
		t.Fatal(err)
	}
	parsed := struct {
		Postgresql struct{ Parameters map[string]string }
	}{}
	if err := yaml.Unmarshal([]byte(result), &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.Postgresql.Parameters
}

func TestAddConfiguration(t *testing.T) {
	root := t.TempDir()
	mountImage(t, root, "vector", "vector.so")
	mountImage(t, root, "cron", "pg_cron.so")
	vector := bestgresv1.ExtensionSpec{Name: "vector"}
	cron := bestgresv1.ExtensionSpec{Name: "cron", SharedPreloadLibraries: []string{"pg_cron", "missing"}}

	got := parametersFor(t, "citus: {group: 1}", root, vector, cron)
	want := map[string]string{
		"extension_control_path":   "$system:" + root + "/vector/share:" + root + "/cron/share",
		"dynamic_library_path":     "$libdir:" + root + "/vector/lib:" + root + "/cron/lib",
		"shared_preload_libraries": "pg_cron",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// What the user set stays, and nothing is listed twice
	got = parametersFor(t, `postgresql: {parameters: {work_mem: 8MB, shared_preload_libraries: "auto_explain, pg_cron", dynamic_library_path: "$libdir:/other"}}`, root, cron)
	want = map[string]string{
		"work_mem":                 "8MB",
		"extension_control_path":   "$system:" + root + "/cron/share",
		"dynamic_library_path":     "$libdir:/other:" + root + "/cron/lib",
		"shared_preload_libraries": "auto_explain, pg_cron",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNoExtensionsLeaveTheConfigurationAlone(t *testing.T) {
	config := "a: 1 # comment"
	if got, err := AddConfiguration(config, "[]", MountDir); err != nil || got != config {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestCheckFiles(t *testing.T) {
	root := t.TempDir()
	mountImage(t, root, "cron", "pg_cron.so")
	if err := os.Mkdir(filepath.Join(root, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if problem := CheckFiles(root, "cron", []string{"pg_cron"}); problem != "" {
		t.Errorf("unexpected problem: %s", problem)
	}
	if problem := CheckFiles(root, "cron", []string{"other"}); !strings.Contains(problem, "lib/other.so") {
		t.Errorf("a missing library is not reported: %q", problem)
	}
	// Old Kubernetes versions ignore the image and mount an empty directory
	if problem := CheckFiles(root, "empty", nil); !strings.Contains(problem, "1.35") {
		t.Errorf("an empty mount is not reported: %q", problem)
	}
}
