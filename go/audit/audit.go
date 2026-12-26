// Package audit describes how pgAudit is set up. The operator passes the settings to the controller in
// the pod, which adds them to the configuration of PostgreSQL and reads its log.
package audit

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"

	"gopkg.in/yaml.v2"
)

const (
	// EnvVar has the AuditSpec of a pod. It is part of the pod and not of a ConfigMap, because only a
	// controller that reads the log may start PostgreSQL with these settings.
	EnvVar = "BESTGRES_AUDIT"
	// Library is what PostgreSQL has to preload, and also the name of the extension
	Library = "pgaudit"

	// Active is the value of topology.AuditAnnotation on a pod that records what it should
	Active = "active"

	// logName is the file with what does not come from PostgreSQL's own logging, such as the output of
	// archive_command. PostgreSQL adds .json for the log itself.
	logName = "postgresql"
)

// Env returns the value of EnvVar
func Env(spec *bestgresv1.AuditSpec) string {
	// Encoding strings and booleans cannot fail
	encoded, _ := json.Marshal(spec)
	return string(encoded)
}

// Parse is the reverse of Env
func Parse(env string) (*bestgresv1.AuditSpec, error) {
	spec := &bestgresv1.AuditSpec{}
	if err := json.Unmarshal([]byte(env), spec); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", EnvVar, err)
	}
	return spec, nil
}

// Classes returns the value of pgaudit.log
func Classes(spec *bestgresv1.AuditSpec) string {
	if len(spec.Classes) == 0 {
		return "none"
	}
	return strings.Join(spec.Classes, ",")
}

// AddConfiguration adds audit logging to a Patroni configuration in YAML. PostgreSQL writes its log as
// JSON to logDirectory, where the pipes of OpenLog have to exist. Each entry is one line there. On
// stderr, a statement with several lines is spread over several entries of the container log, and long
// ones can be mixed up with those of other sessions.
func AddConfiguration(config string, spec *bestgresv1.AuditSpec, logDirectory string) (string, error) {
	parsed := map[interface{}]interface{}{}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		return "", err
	}
	parameters := extensions.Section(extensions.Section(parsed, "postgresql"), "parameters")
	extensions.AddToList(parameters, "shared_preload_libraries", "", ",", Library)

	for name, value := range map[string]string{
		"pgaudit.log":           Classes(spec),
		"pgaudit.log_catalog":   onOff(spec.Catalog),
		"pgaudit.log_parameter": onOff(spec.Parameters),
		"pgaudit.role":          spec.Role,

		"logging_collector":        "on",
		"log_destination":          "jsonlog",
		"log_directory":            logDirectory,
		"log_filename":             logName,
		"log_rotation_age":         "0",
		"log_rotation_size":        "0",
		"log_truncate_on_rotation": "off",
	} {
		parameters[name] = value
	}
	for name, value := range map[string]string{
		// One entry for each table that a statement uses, with its name
		"pgaudit.log_relation": "on",
		"log_connections":      "authentication,authorization",
		"log_disconnections":   "on",
	} {
		if _, set := parameters[name]; !set {
			parameters[name] = value
		}
	}
	// Audit entries have the level LOG, which these two leave out
	if level := strings.ToLower(fmt.Sprint(parameters["log_min_messages"])); strings.Contains(level, "fatal") || strings.Contains(level, "panic") {
		delete(parameters, "log_min_messages")
	}
	result, err := yaml.Marshal(parsed)
	return string(result), err
}

func onOff(value bool) string {
	if value {
		return "on"
	}
	return "off"
}

// HasLibrary tells whether the database image below root has pgAudit
func HasLibrary(root string) bool {
	found, _ := filepath.Glob(filepath.Join(root, "usr/lib/postgresql/*/lib", Library+".so"))
	return len(found) > 0
}
