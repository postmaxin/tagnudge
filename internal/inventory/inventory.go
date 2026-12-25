// Package inventory lists the workloads in the cluster and the images they run.
package inventory

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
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
	// NotAlwaysPulled holds the images of Images that some container pulls
	// with a policy other than Always.
	NotAlwaysPulled map[string]bool
	// Release is the owning HelmRelease, nil for workloads not installed by one.
	Release *ReleaseRef
	// Running maps image (as written) to the distinct digests the workload's
	// pods report running ("sha256:..."), sorted. Images with no running pod
	// are absent.
	Running map[string][]string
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
	pods, err := k.podsByOwner(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	var out []Workload
	add := func(kind string, obj metav1.ObjectMeta, tpl corev1.PodSpec) {
		w := Workload{
			Namespace: obj.Namespace, Kind: kind, Name: obj.Name,
			Images: images(tpl), NotAlwaysPulled: notAlwaysPulled(tpl),
		}
		if n, ns := obj.Labels[HelmNameLabel], obj.Labels[HelmNamespaceLabel]; n != "" && ns != "" {
			w.Release = &ReleaseRef{Namespace: ns, Name: n}
		}
		w.Running = running(pods[owner{obj.Namespace, kind, obj.Name}], tpl)
		out = append(out, w)
	}

	deps, err := k.Client.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	for _, d := range deps.Items {
		add("Deployment", d.ObjectMeta, d.Spec.Template.Spec)
	}
	sts, err := k.Client.AppsV1().StatefulSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list statefulsets: %w", err)
	}
	for _, s := range sts.Items {
		add("StatefulSet", s.ObjectMeta, s.Spec.Template.Spec)
	}
	dss, err := k.Client.AppsV1().DaemonSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list daemonsets: %w", err)
	}
	for _, d := range dss.Items {
		add("DaemonSet", d.ObjectMeta, d.Spec.Template.Spec)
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

// notAlwaysPulled reports the images whose node-cached copy a new pod may
// reuse. The API server fills in imagePullPolicy, so it is never empty here.
func notAlwaysPulled(spec corev1.PodSpec) map[string]bool {
	out := map[string]bool{}
	for _, cs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range cs {
			if c.Image != "" && c.ImagePullPolicy != corev1.PullAlways {
				out[c.Image] = true
			}
		}
	}
	return out
}

// owner identifies a workload as the owner of pods.
type owner struct{ namespace, kind, name string }

// ownerOf returns the workload that controls p. A Deployment's pods are
// controlled by a ReplicaSet named <deployment>-<pod-template-hash>, so the
// Deployment's name follows from the pod alone, without listing ReplicaSets.
func ownerOf(p corev1.Pod) (owner, bool) {
	ref := metav1.GetControllerOfNoCopy(&p)
	if ref == nil || ref.APIVersion != "apps/v1" {
		return owner{}, false
	}
	switch ref.Kind {
	case "StatefulSet", "DaemonSet":
		return owner{p.Namespace, ref.Kind, ref.Name}, true
	case "ReplicaSet":
		hash := p.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
		name, ok := strings.CutSuffix(ref.Name, "-"+hash)
		if hash == "" || !ok {
			return owner{}, false // a bare ReplicaSet
		}
		return owner{p.Namespace, "Deployment", name}, true
	}
	return owner{}, false
}

// podsByOwner lists every pod once and groups them by controlling workload,
// each group in pod-name order.
func (k *Kube) podsByOwner(ctx context.Context) (map[owner][]corev1.Pod, error) {
	pods, err := k.Client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
	out := map[owner][]corev1.Pod{}
	for _, p := range pods.Items {
		if o, ok := ownerOf(p); ok {
			out[o] = append(out[o], p)
		}
	}
	return out, nil
}

// running collects, per image as written in the template, every distinct digest
// the workload's pods report, so one current replica cannot hide a stale one.
func running(pods []corev1.Pod, tpl corev1.PodSpec) map[string][]string {
	out := map[string][]string{}
	want := map[string]string{} // container name -> image from the template
	for _, cs := range [][]corev1.Container{tpl.InitContainers, tpl.Containers} {
		for _, c := range cs {
			want[c.Name] = c.Image
		}
	}
	for _, p := range pods {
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
			if d := digestOf(st.ImageID); d != "" && !slices.Contains(out[img], d) {
				out[img] = append(out[img], d)
			}
		}
	}
	for _, digests := range out {
		slices.Sort(digests)
	}
	return out
}

// digestOf extracts "sha256:..." from an imageID such as
// "docker.io/library/busybox@sha256:abc".
func digestOf(imageID string) string {
	if _, d, ok := strings.Cut(imageID, "@"); ok && strings.HasPrefix(d, "sha256:") {
		return d
	}
	return ""
}
