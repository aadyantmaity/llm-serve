package kube

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	ns   = "llm-serve"
	name = "llama-server"
)

func deployment(replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
	}
}

// newClient returns a fake clientset holding objs, with the deployments/scale
// subresource emulated. The fake's object tracker stores whole objects and
// doesn't know how to turn a Deployment into a Scale, so we add reactors that
// do what the real API server does: project spec.replicas into a Scale on
// GET, and write it back into the Deployment on UPDATE.
func newClient(objs ...runtime.Object) *fake.Clientset {
	c := fake.NewClientset(objs...)
	gvr := appsv1.SchemeGroupVersion.WithResource("deployments")
	c.PrependReactor("get", "deployments", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if act.GetSubresource() != "scale" {
			return false, nil, nil
		}
		get := act.(k8stesting.GetAction)
		obj, err := c.Tracker().Get(gvr, get.GetNamespace(), get.GetName())
		if err != nil {
			return true, nil, err
		}
		d := obj.(*appsv1.Deployment)
		return true, &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace, ResourceVersion: d.ResourceVersion},
			Spec:       autoscalingv1.ScaleSpec{Replicas: *d.Spec.Replicas},
		}, nil
	})
	c.PrependReactor("update", "deployments", func(act k8stesting.Action) (bool, runtime.Object, error) {
		if act.GetSubresource() != "scale" {
			return false, nil, nil
		}
		scale := act.(k8stesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
		obj, err := c.Tracker().Get(gvr, scale.Namespace, scale.Name)
		if err != nil {
			return true, nil, err
		}
		d := obj.(*appsv1.Deployment).DeepCopy()
		d.Spec.Replicas = &scale.Spec.Replicas
		if err := c.Tracker().Update(gvr, d, d.Namespace); err != nil {
			return true, nil, err
		}
		return true, scale, nil
	})
	return c
}

func getReplicas(t *testing.T, c *fake.Clientset) int32 {
	t.Helper()
	d, err := c.AppsV1().Deployments(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return *d.Spec.Replicas
}

func TestReplicas(t *testing.T) {
	c := newClient(deployment(3))
	got, err := NewActuator(c, ns, name).Replicas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != 3 {
		t.Errorf("Replicas() = %d, want 3", got)
	}
}

func TestSetReplicas(t *testing.T) {
	for _, n := range []int{0, 1, 4} {
		c := newClient(deployment(2))
		if err := NewActuator(c, ns, name).SetReplicas(context.Background(), n); err != nil {
			t.Fatalf("SetReplicas(%d): %v", n, err)
		}
		if got := getReplicas(t, c); got != int32(n) {
			t.Errorf("after SetReplicas(%d), spec.replicas = %d", n, got)
		}
	}
}

// TestUsesScaleSubresource checks we only touch deployments/scale, which is
// what the RBAC Role in deploy/base/scaler-rbac.yaml grants.
func TestUsesScaleSubresource(t *testing.T) {
	c := newClient(deployment(1))
	a := NewActuator(c, ns, name)
	if _, err := a.Replicas(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.SetReplicas(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if err := a.SetReplicas(context.Background(), 2); err != nil { // no-op
		t.Fatal(err)
	}
	var verbs []string
	for _, act := range c.Actions() {
		if act.GetSubresource() != "scale" || act.GetResource().Resource != "deployments" {
			t.Errorf("unexpected API call %s %s/%s", act.GetVerb(), act.GetResource().Resource, act.GetSubresource())
		}
		verbs = append(verbs, act.GetVerb())
	}
	want := []string{"get", "get", "update", "get"} // the no-op set does not write
	if len(verbs) != len(want) {
		t.Fatalf("verbs = %v, want %v", verbs, want)
	}
	for i := range want {
		if verbs[i] != want[i] {
			t.Fatalf("verbs = %v, want %v", verbs, want)
		}
	}
}

func TestErrors(t *testing.T) {
	t.Run("missing deployment", func(t *testing.T) {
		a := NewActuator(newClient(), ns, name)
		if _, err := a.Replicas(context.Background()); err == nil {
			t.Error("Replicas: expected error")
		}
		if err := a.SetReplicas(context.Background(), 1); err == nil {
			t.Error("SetReplicas: expected error")
		}
	})
	t.Run("conflict on update is returned, not retried", func(t *testing.T) {
		c := newClient(deployment(1))
		c.PrependReactor("update", "deployments", func(act k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, name, nil)
		})
		err := NewActuator(c, ns, name).SetReplicas(context.Background(), 3)
		if !apierrors.IsConflict(err) {
			t.Errorf("err = %v, want a Conflict", err)
		}
		if got := getReplicas(t, c); got != 1 {
			t.Errorf("spec.replicas = %d, want unchanged 1", got)
		}
	})
}
