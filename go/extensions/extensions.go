// Package extensions describes how extension images are mounted next to the database. The operator
// and the controller in the pod both use it.
package extensions

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	bestgresv1 "bestgres/api/v1"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
)

const (
	// MountDir holds one directory for each extension image
	MountDir = "/extensions"
	// OldMountDir has the images of the previous major version during an upgrade
	OldMountDir = "/extensions-old"
	// EnvVar tells the controller in the pod which images are mounted. It is part of the pod, and not
	// of a ConfigMap, because the settings of a pod must match its own volumes during a rolling update.
	EnvVar = "BESTGRES_EXTENSIONS"
)

// Mounted is an extension image of a pod, as passed in EnvVar
type Mounted struct {
	Name    string   `json:"name"`
	Preload []string `json:"preload,omitempty"`
}

// Mounts returns the volumes and mounts that put the images below root, which is MountDir for a
// database. Another root makes it possible to mount a second set in the same pod. Kubernetes pulls
// the images like those of containers.
func Mounts(specs []bestgresv1.ExtensionSpec, root string) ([]corev1.Volume, []corev1.VolumeMount) {
	volumes, mounts := []corev1.Volume{}, []corev1.VolumeMount{}
	for _, spec := range specs {
		path := filepath.Join(root, spec.Name)
		volumes = append(volumes, corev1.Volume{
			Name: VolumeName(root, spec.Name),
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
				Reference:  spec.Image,
				PullPolicy: spec.ImagePullPolicy,
			}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: VolumeName(root, spec.Name), MountPath: path, ReadOnly: true})
	}
	return volumes, mounts
}

// InTemplate returns the images that a pod template mounts below MountDir
func InTemplate(template *corev1.PodTemplateSpec) []bestgresv1.ExtensionSpec {
	preload := map[string][]string{}
	for _, container := range template.Spec.Containers {
		for _, variable := range container.Env {
			mounted := []Mounted{}
			if variable.Name == EnvVar && json.Unmarshal([]byte(variable.Value), &mounted) == nil {
				for _, extension := range mounted {
					preload[extension.Name] = extension.Preload
				}
			}
		}
	}
	var specs []bestgresv1.ExtensionSpec
	for _, volume := range template.Spec.Volumes {
		if name, found := strings.CutPrefix(volume.Name, VolumeName(MountDir, "")); found && volume.Image != nil {
			specs = append(specs, bestgresv1.ExtensionSpec{Name: name, Image: volume.Image.Reference,
				ImagePullPolicy: volume.Image.PullPolicy, SharedPreloadLibraries: preload[name]})
		}
	}
	return specs
}

// VolumeName returns the name of the pod volume of an extension that is mounted below root
func VolumeName(root, extension string) string {
	return strings.ReplaceAll(strings.Trim(root, "/"), "/", "-") + "-" + extension
}

// Env returns the value of EnvVar
func Env(specs []bestgresv1.ExtensionSpec) (string, error) {
	mounted := []Mounted{}
	for _, spec := range specs {
		mounted = append(mounted, Mounted{Name: spec.Name, Preload: spec.SharedPreloadLibraries})
	}
	encoded, err := json.Marshal(mounted)
	return string(encoded), err
}

// HasImage tells whether a pod mounts the image that the spec asks for
func HasImage(pod *corev1.Pod, spec bestgresv1.ExtensionSpec) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == VolumeName(MountDir, spec.Name) {
			return volume.Image != nil && volume.Image.Reference == spec.Image
		}
	}
	return false
}

// CheckFiles returns what is wrong with a mounted image, or an empty string
func CheckFiles(root, name string, preload []string) string {
	entries, err := os.ReadDir(filepath.Join(root, name))
	if err != nil || len(entries) == 0 {
		return "the image is empty. Kubernetes can mount images from version 1.35, with containerd 2.1 or CRI-O 1.31"
	}
	for _, library := range preload {
		if _, err := os.Stat(libraryPath(root, name, library)); err != nil {
			return fmt.Sprintf("the image has no library lib/%s.so to preload", library)
		}
	}
	return ""
}

func libraryPath(root, name, library string) string {
	return filepath.Join(root, name, "lib", strings.TrimSuffix(library, ".so")+".so")
}

// AddConfiguration adds the mounted images to a Patroni configuration in YAML. Settings that are
// already there are kept and extended. A missing library is left out, because Postgres would not
// start with it.
func AddConfiguration(config, env, root string) (string, error) {
	mounted := []Mounted{}
	if err := json.Unmarshal([]byte(env), &mounted); err != nil {
		return "", fmt.Errorf("parsing %s: %w", EnvVar, err)
	}
	if len(mounted) == 0 {
		return config, nil
	}
	parsed := map[interface{}]interface{}{}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		return "", err
	}
	parameters := Section(Section(parsed, "postgresql"), "parameters")
	for _, extension := range mounted {
		// Postgres looks in the directory "extension" below each of these
		AddToList(parameters, "extension_control_path", "$system", ":", filepath.Join(root, extension.Name, "share"))
		AddToList(parameters, "dynamic_library_path", "$libdir", ":", filepath.Join(root, extension.Name, "lib"))
		for _, library := range extension.Preload {
			if _, err := os.Stat(libraryPath(root, extension.Name, library)); err == nil {
				AddToList(parameters, "shared_preload_libraries", "", ",", library)
			}
		}
	}
	result, err := yaml.Marshal(parsed)
	return string(result), err
}

// AddToList appends an item to a setting that is a list, unless it is in there
func AddToList(parameters map[interface{}]interface{}, name, initial, separator, item string) {
	current, _ := parameters[name].(string)
	if strings.TrimSpace(current) == "" {
		current = initial
	}
	items := []string{}
	for _, existing := range strings.Split(current, separator) {
		if existing = strings.TrimSpace(existing); existing == item {
			return
		} else if existing != "" {
			items = append(items, existing)
		}
	}
	parameters[name] = strings.Join(append(items, item), separator)
}

// Section returns a part of a configuration, and adds it if it is missing
func Section(config map[interface{}]interface{}, name string) map[interface{}]interface{} {
	if existing, ok := config[name].(map[interface{}]interface{}); ok {
		return existing
	}
	added := map[interface{}]interface{}{}
	config[name] = added
	return added
}
