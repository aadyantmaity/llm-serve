// Package kube talks to the Kubernetes API: it reads and sets the replica
// count of one Deployment (Actuator), and it lists the router replicas from
// their EndpointSlices (RouterLister).
package kube

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Actuator changes the replica count of one Deployment through its scale
// subresource (GET/PUT .../deployments/<name>/scale).
//
// Why the scale subresource instead of updating the Deployment object:
//   - Least privilege: RBAC can grant "update deployments/scale" without
//     "update deployments". The scaler can change the replica count and
//     nothing else; it can't swap the image or the command.
//   - Smaller blast radius: a Scale object has only spec.replicas, so a bug
//     here can't clobber fields another controller or `kubectl apply` owns.
//   - It's the same interface HPA, KEDA and `kubectl scale` use.
type Actuator struct {
	client    kubernetes.Interface
	namespace string
	name      string
}

// NewActuator returns an Actuator for Deployment namespace/name.
func NewActuator(client kubernetes.Interface, namespace, name string) *Actuator {
	return &Actuator{client: client, namespace: namespace, name: name}
}

// Replicas returns the Deployment's desired replica count (spec.replicas).
//
// We read spec, not status: spec is what we last asked for, including pods
// that are still starting. Reading status would make a cold start look like
// "too few replicas" and invite a second scale-up.
func (a *Actuator) Replicas(ctx context.Context) (int, error) {
	s, err := a.client.AppsV1().Deployments(a.namespace).GetScale(ctx, a.name, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("get scale %s/%s: %w", a.namespace, a.name, err)
	}
	return int(s.Spec.Replicas), nil
}

// SetReplicas sets spec.replicas to n.
//
// It reads the Scale and writes it back with the same resourceVersion, so the
// API server rejects the write with a Conflict if someone else (kubectl, a
// second scaler) changed the Deployment in between. We don't retry here: the
// loop runs again in a couple of seconds, re-reads the current state and
// decides afresh, which is safer than blindly re-applying a stale decision.
func (a *Actuator) SetReplicas(ctx context.Context, n int) error {
	deployments := a.client.AppsV1().Deployments(a.namespace)
	s, err := deployments.GetScale(ctx, a.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get scale %s/%s: %w", a.namespace, a.name, err)
	}
	if int(s.Spec.Replicas) == n {
		return nil
	}
	s.Spec.Replicas = int32(n)
	if _, err := deployments.UpdateScale(ctx, a.name, s, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update scale %s/%s to %d: %w", a.namespace, a.name, n, err)
	}
	return nil
}

// NewClientset builds a clientset. Inside a pod it uses the in-cluster config
// (the ServiceAccount token mounted by Kubernetes). Outside a cluster, for
// local development and the kind test, it falls back to a kubeconfig: the
// given path, else $KUBECONFIG, else ~/.kube/config.
func NewClientset(kubeconfig string) (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		if kubeconfig != "" {
			rules.ExplicitPath = kubeconfig
		}
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("no in-cluster config and no usable kubeconfig: %w", err)
		}
	}
	return kubernetes.NewForConfig(cfg)
}
