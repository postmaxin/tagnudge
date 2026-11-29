// Package inventory lists the workloads in the cluster and the images they run.
package inventory

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Labels helm-controller puts on everything a HelmRelease installs.
const (
	HelmNameLabel      = "helm.toolkit.fluxcd.io/name"
	HelmNamespaceLabel = "helm.toolkit.fluxcd.io/namespace"
)

// ReleaseRef names the HelmRelease that owns a workload.
type ReleaseRef struct{ Namespace, Name string }

func (r ReleaseRef) String() string { return r.Namespace + "/" + r.Name }

// Workload is one Deployment, StatefulSet or DaemonSet.
type Workload struct {
	Namespace string
	Kind      string
	Name      string
	// Images are the distinct container and init container images as written.
	Images []string
	// Release is the owning HelmRelease, nil for workloads not installed by one.
	Release *ReleaseRef
	// Running maps image (as written) to the digest the workload's pods
	// report running ("sha256:..."). Images with no running pod are absent.
	Running map[string]string
}

// ID is "namespace/Kind/name".
func (w Workload) ID() string { return w.Namespace + "/" + w.Kind + "/" + w.Name }

// Lister lists workloads.
type Lister interface {
	List(ctx context.Context) ([]Workload, error)
}

// Kube lists workloads with a Kubernetes client.
type Kube struct{ Client kubernetes.Interface }

// List implements Lister. It reads all namespaces.
func (k *Kube) List(ctx context.Context) ([]Workload, error) {
	var out []Workload
	add := func(kind string, obj metav1.ObjectMeta, sel *metav1.LabelSelector, tpl corev1.PodSpec) error {
		w := Workload{
			Namespace: obj.Namespace, Kind: kind, Name: obj.Name,
			Images: images(tpl),
		}
		if n, ns := obj.Labels[HelmNameLabel], obj.Labels[HelmNamespaceLabel]; n != "" && ns != "" {
			w.Release = &ReleaseRef{Namespace: ns, Name: n}
		}
		running, err := k.running(ctx, obj.Namespace, sel, tpl)
		if err != nil {
			return fmt.Errorf("%s/%s/%s pods: %w", obj.Namespace, kind, obj.Name, err)
		}
		w.Running = running
		out = append(out, w)
		return nil
	}

	deps, err := k.Client.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	for _, d := range deps.Items {
		if err := add("Deployment", d.ObjectMeta, d.Spec.Selector, d.Spec.Template.Spec); err != nil {
			return nil, err
		}
	}
	sts, err := k.Client.AppsV1().StatefulSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	for _, s := range sts.Items {
		if err := add("StatefulSet", s.ObjectMeta, s.Spec.Selector, s.Spec.Template.Spec); err != nil {
			return nil, err
		}
	}
	dss, err := k.Client.AppsV1().DaemonSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list daemonsets: %w", err)
	}
	for _, d := range dss.Items {
		if err := add("DaemonSet", d.ObjectMeta, d.Spec.Selector, d.Spec.Template.Spec); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out, nil
}

func images(spec corev1.PodSpec) []string {
	seen := map[string]bool{}
	var out []string
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range cs {
			if c.Image != "" && !seen[c.Image] {
				seen[c.Image] = true
				out = append(out, c.Image)
			}
		}
	}
	sort.Strings(out)
	return out
}

// running collects, per image as written in the template, the digest the
// workload's pods report. Pods are matched by the workload's selector. If the
// pods disagree (mid-rollout) the first digest in pod-name order is used,
// which is stable between sweeps.
func (k *Kube) running(ctx context.Context, ns string, sel *metav1.LabelSelector, tpl corev1.PodSpec) (map[string]string, error) {
	out := map[string]string{}
	if sel == nil {
		return out, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return nil, err
	}
	pods, err := k.Client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	want := map[string]string{} // container name -> image from the template
	for _, cs := range [][]corev1.Container{tpl.InitContainers, tpl.Containers} {
		for _, c := range cs {
			want[c.Name] = c.Image
		}
	}
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue // terminal pods keep stale digests until garbage collected
		}
		declared := map[string]string{} // container name -> image the pod was created with
		for _, cs := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
			for _, c := range cs {
				declared[c.Name] = c.Image
			}
		}
		statuses := append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...)
		for _, st := range statuses {
			img, ok := want[st.Name]
			// A pod from before a template change still runs the old image.
			if !ok || declared[st.Name] != img {
				continue
			}
			if _, done := out[img]; done {
				continue
			}
			if d := digestOf(st.ImageID); d != "" {
				out[img] = d
			}
		}
	}
	return out, nil
}

// digestOf extracts "sha256:..." from an imageID such as
// "docker.io/library/busybox@sha256:abc".
func digestOf(imageID string) string {
	if _, d, ok := strings.Cut(imageID, "@"); ok && strings.HasPrefix(d, "sha256:") {
		return d
	}
	return ""
}
