package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestUpdateAnnotationsWhilePatroniChangesThePod(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "db-0", Namespace: "test", Annotations: map[string]string{"status": "old"}}}
	// Patroni changes the pod after every read, so a full update always comes too late
	c := fake.NewClientBuilder().WithObjects(pod).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return errors.NewConflict(schema.GroupResource{Resource: "pods"}, "db-0", nil)
		},
	}).Build()

	if err := updateAnnotations(c, "db-0", "test", map[string]string{bgClusterInitializedAnnotation: "true"}); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations[bgClusterInitializedAnnotation] != "true" || got.Annotations["status"] != "old" {
		t.Errorf("annotations: %v", got.Annotations)
	}
}
