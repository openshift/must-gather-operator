package mustgather

import (
	"testing"

	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestClusterMustGatherPolicyPredicate(t *testing.T) {
	p := isClusterMustGatherPolicy()
	cluster := &mustgatherv1alpha1.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: mustGatherPolicyName, Generation: 1}}
	other := cluster.DeepCopy()
	other.Name = "other"

	if !p.Create(event.CreateEvent{Object: cluster}) || p.Create(event.CreateEvent{Object: other}) || p.Create(event.CreateEvent{}) {
		t.Fatal("create should accept only cluster")
	}
	if !p.Delete(event.DeleteEvent{Object: cluster}) || p.Delete(event.DeleteEvent{Object: other}) {
		t.Fatal("delete should accept only cluster")
	}
	if p.Generic(event.GenericEvent{Object: cluster}) {
		t.Fatal("generic events should be ignored")
	}

	updated := cluster.DeepCopy()
	updated.Generation = 2
	if !p.Update(event.UpdateEvent{ObjectOld: cluster, ObjectNew: updated}) {
		t.Fatal("generation change should enqueue")
	}
	same := cluster.DeepCopy()
	same.ResourceVersion = "9"
	if p.Update(event.UpdateEvent{ObjectOld: cluster, ObjectNew: same}) {
		t.Fatal("resourceVersion-only update should not enqueue")
	}
	renamed := cluster.DeepCopy()
	renamed.Name = "other"
	renamed.Generation = 2
	if p.Update(event.UpdateEvent{ObjectOld: cluster, ObjectNew: renamed}) || p.Update(event.UpdateEvent{}) {
		t.Fatal("non-cluster or empty update should not enqueue")
	}
}
