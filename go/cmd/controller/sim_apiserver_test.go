package controller

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// simServer is a Kubernetes API server for one namespace. It has the parts that decide whether a
// controller recovers: optimistic locking, UIDs, generations, finalizers, updates that change
// nothing, and a history of every kind that watches follow at their own pace.
//
// It does not know about validation or default values of the CRDs.
type simServer struct {
	scheme  *runtime.Scheme
	objects map[string]map[string]client.Object // by kind and name
	history map[string][]simEvent
	version int
}

// simEvent is the state of an object after a change. The object is never modified again.
type simEvent struct {
	object  client.Object
	deleted bool
}

func newSimServer(scheme *runtime.Scheme) *simServer {
	return &simServer{scheme: scheme, objects: map[string]map[string]client.Object{}, history: map[string][]simEvent{}}
}

func (s *simServer) kindOf(object runtime.Object) schema.GroupVersionKind {
	gvk, err := apiutil.GVKForObject(object, s.scheme)
	if err != nil {
		panic(err)
	}
	return gvk
}

func resourceOf(gvk schema.GroupVersionKind) schema.GroupResource {
	return schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}
}

func fieldOf(object client.Object, name string) reflect.Value {
	return reflect.ValueOf(object).Elem().FieldByName(name)
}

// normalize sends the object through JSON, like a real request. This drops empty fields and cuts
// timestamps to seconds.
func (s *simServer) normalize(object client.Object) client.Object {
	encoded, err := json.Marshal(object)
	if err != nil {
		panic(err)
	}
	result := reflect.New(reflect.TypeOf(object).Elem()).Interface().(client.Object)
	if err := json.Unmarshal(encoded, result); err != nil {
		panic(err)
	}
	result.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
	return result
}

func copyInto(target, source client.Object) {
	reflect.ValueOf(target).Elem().Set(reflect.ValueOf(source.DeepCopyObject()).Elem())
}

func (s *simServer) store(kind string, object client.Object) {
	s.version++
	object.SetResourceVersion(strconv.Itoa(s.version))
	if s.objects[kind] == nil {
		s.objects[kind] = map[string]client.Object{}
	}
	s.objects[kind][object.GetName()] = object
	s.history[kind] = append(s.history[kind], simEvent{object: object})
}

func (s *simServer) remove(kind string, object client.Object) {
	s.version++
	last := object.DeepCopyObject().(client.Object)
	last.SetResourceVersion(strconv.Itoa(s.version))
	delete(s.objects[kind], object.GetName())
	s.history[kind] = append(s.history[kind], simEvent{object: last, deleted: true})
}

func (s *simServer) get(object client.Object, name string) error {
	gvk := s.kindOf(object)
	found := s.objects[gvk.Kind][name]
	if found == nil {
		return apierrors.NewNotFound(resourceOf(gvk), name)
	}
	copyInto(object, found)
	return nil
}

func (s *simServer) create(object client.Object) error {
	gvk := s.kindOf(object)
	if object.GetResourceVersion() != "" {
		return apierrors.NewBadRequest("resourceVersion should not be set on objects to be created")
	}
	if s.objects[gvk.Kind][object.GetName()] != nil {
		return apierrors.NewAlreadyExists(resourceOf(gvk), object.GetName())
	}
	created := s.normalize(object)
	created.SetUID(types.UID(fmt.Sprintf("uid-%d", s.version+1)))
	created.SetCreationTimestamp(metav1.NewTime(time.Now().Truncate(time.Second)))
	created.SetDeletionTimestamp(nil)
	created.SetGeneration(1)
	if status := fieldOf(created, "Status"); status.IsValid() {
		status.SetZero()
	}
	s.store(gvk.Kind, created)
	copyInto(object, created)
	return nil
}

func (s *simServer) update(object client.Object, statusOnly bool) error {
	gvk := s.kindOf(object)
	current := s.objects[gvk.Kind][object.GetName()]
	if current == nil {
		return apierrors.NewNotFound(resourceOf(gvk), object.GetName())
	}
	if object.GetUID() != "" && object.GetUID() != current.GetUID() {
		return apierrors.NewConflict(resourceOf(gvk), object.GetName(), fmt.Errorf("the UID does not match"))
	}
	if version := object.GetResourceVersion(); version != "" && version != current.GetResourceVersion() {
		return apierrors.NewConflict(resourceOf(gvk), object.GetName(), fmt.Errorf("the object has been modified"))
	} else if version == "" && gvk.Group == "bestgres.io" {
		return apierrors.NewInvalid(gvk.GroupKind(), object.GetName(), nil)
	}

	updated := s.normalize(object)
	if statusOnly {
		status := fieldOf(updated, "Status")
		updated = current.DeepCopyObject().(client.Object)
		fieldOf(updated, "Status").Set(status)
	} else {
		if status := fieldOf(updated, "Status"); status.IsValid() {
			status.Set(fieldOf(current.DeepCopyObject().(client.Object), "Status"))
		}
		updated.SetUID(current.GetUID())
		updated.SetCreationTimestamp(current.GetCreationTimestamp())
		updated.SetDeletionTimestamp(current.GetDeletionTimestamp())
		updated.SetGeneration(current.GetGeneration())
		if spec := fieldOf(updated, "Spec"); spec.IsValid() &&
			!equality.Semantic.DeepEqual(spec.Interface(), fieldOf(current, "Spec").Interface()) {
			updated.SetGeneration(current.GetGeneration() + 1)
		}
	}
	updated.SetResourceVersion(current.GetResourceVersion())
	switch {
	case equality.Semantic.DeepEqual(updated, current):
		// Nothing is stored and no watch hears of it
	case updated.GetDeletionTimestamp() != nil && len(updated.GetFinalizers()) == 0:
		s.remove(gvk.Kind, updated)
	default:
		s.store(gvk.Kind, updated)
	}
	copyInto(object, updated)
	return nil
}

func (s *simServer) patch(object client.Object, patch client.Patch, statusOnly bool) error {
	gvk := s.kindOf(object)
	if patch.Type() != types.MergePatchType {
		panic("the simulated API server only knows merge patches, not " + patch.Type())
	}
	data, err := patch.Data(object)
	if err != nil {
		return err
	}
	current := s.objects[gvk.Kind][object.GetName()]
	if current == nil {
		return apierrors.NewNotFound(resourceOf(gvk), object.GetName())
	}
	encoded, err := json.Marshal(current)
	if err != nil {
		panic(err)
	}
	var document, changes map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		panic(err)
	}
	if err := json.Unmarshal(data, &changes); err != nil {
		return err
	}
	if encoded, err = json.Marshal(mergeJSON(document, changes)); err != nil {
		return err
	}
	patched := reflect.New(reflect.TypeOf(object).Elem()).Interface().(client.Object)
	if err := json.Unmarshal(encoded, patched); err != nil {
		return err
	}
	if err := s.update(patched, statusOnly); err != nil {
		return err
	}
	copyInto(object, patched)
	return nil
}

func mergeJSON(document, changes map[string]any) map[string]any {
	if document == nil {
		document = map[string]any{}
	}
	for key, value := range changes {
		if value == nil {
			delete(document, key)
		} else if nested, ok := value.(map[string]any); ok {
			existing, _ := document[key].(map[string]any)
			document[key] = mergeJSON(existing, nested)
		} else {
			document[key] = value
		}
	}
	return document
}

func (s *simServer) delete(object client.Object, preconditions *metav1.Preconditions) error {
	gvk := s.kindOf(object)
	current := s.objects[gvk.Kind][object.GetName()]
	if current == nil {
		return apierrors.NewNotFound(resourceOf(gvk), object.GetName())
	}
	if preconditions != nil {
		if preconditions.UID != nil && *preconditions.UID != current.GetUID() ||
			preconditions.ResourceVersion != nil && *preconditions.ResourceVersion != current.GetResourceVersion() {
			return apierrors.NewConflict(resourceOf(gvk), object.GetName(), fmt.Errorf("the precondition does not hold"))
		}
	}
	if len(current.GetFinalizers()) == 0 {
		s.remove(gvk.Kind, current)
	} else if current.GetDeletionTimestamp() == nil {
		deleting := current.DeepCopyObject().(client.Object)
		now := metav1.NewTime(time.Now().Truncate(time.Second))
		deleting.SetDeletionTimestamp(&now)
		s.store(gvk.Kind, deleting)
	}
	return nil
}

// names returns the names of all objects of a kind in a fixed order
func (s *simServer) names(kind string) []string { return sortedKeys(s.objects[kind]) }

func sortedKeys[K interface{ ~string | ~int }, V any](values map[K]V) []K {
	keys := make([]K, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// listInto fills a list from a set of objects. shuffle hides the order, which no client may rely on.
func (s *simServer) listInto(list client.ObjectList, objects map[string]client.Object, selector labels.Selector, shuffle func(int, func(i, j int))) error {
	items := []runtime.Object{}
	for _, name := range sortedKeys(objects) {
		if selector == nil || selector.Matches(labels.Set(objects[name].GetLabels())) {
			items = append(items, objects[name].DeepCopyObject())
		}
	}
	shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	return meta.SetList(list, items)
}

// all returns all objects of a kind, ordered by name. They must not be modified, see find.
func all[T client.Object](s *simServer) []T {
	var kind T
	kind = reflect.New(reflect.TypeOf(kind).Elem()).Interface().(T)
	result := []T{}
	objects := s.objects[s.kindOf(kind).Kind]
	for _, name := range sortedKeys(objects) {
		result = append(result, objects[name].(T))
	}
	return result
}

// find returns a copy of an object that can be modified, or nil
func find[T client.Object](s *simServer, name string) T {
	var none T
	found := reflect.New(reflect.TypeOf(none).Elem()).Interface().(T)
	if s.get(found, name) != nil {
		return none
	}
	return found
}

func (s *simServer) must(err error) {
	if err != nil {
		panic(err)
	}
}

func podIsReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return pod.DeletionTimestamp == nil && condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
