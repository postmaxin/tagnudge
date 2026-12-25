package inventory

import (
	"context"
	"maps"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func podSpec(containers ...corev1.Container) corev1.PodSpec {
	return corev1.PodSpec{Containers: containers}
}

func TestList(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "findster", Name: "api", Labels: map[string]string{
			HelmNameLabel: "findster", HelmNamespaceLabel: "flux-system",
		}},
		Spec: appsv1.DeploymentSpec{Selector: sel, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
			Containers: []corev1.Container{
				{Name: "api", Image: "oci.crackerjack.net/findster/api:meky"},
				{Name: "sidecar", Image: "busybox"},
			},
		}}},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "db", Name: "pg"},
		Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: podSpec(
			corev1.Container{Name: "pg", Image: "postgres:16"})}},
	}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "agent"},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: podSpec(
			corev1.Container{Name: "a", Image: "ghcr.io/x/y@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})}},
	}
	pod := func(name, api string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: deploymentPod("findster", "api", name),
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
				Containers: []corev1.Container{
					{Name: "api", Image: "oci.crackerjack.net/findster/api:meky"},
					{Name: "sidecar", Image: "busybox"},
				},
			},
			Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", ImageID: "docker.io/library/busybox@sha256:bb"}},
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "api", ImageID: api},
					{Name: "sidecar", ImageID: "docker.io/library/busybox@sha256:bb"},
				},
			},
		}
	}
	other := pod("other", "x@sha256:zz")
	other.ObjectMeta = deploymentPod("findster", "api-worker", "other")
	cs := fake.NewSimpleClientset(dep, sts, ds,
		pod("api-1", "oci.crackerjack.net/findster/api@sha256:aa"),
		pod("api-2", "oci.crackerjack.net/findster/api@sha256:cc"),
		other)

	got, err := (&Kube{Client: cs}).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d workloads: %+v", len(got), got)
	}
	// Sorted by ID: db/StatefulSet/pg, findster/Deployment/api, kube-system/DaemonSet/agent.
	if got[0].ID() != "db/StatefulSet/pg" || got[1].ID() != "findster/Deployment/api" || got[2].ID() != "kube-system/DaemonSet/agent" {
		t.Fatalf("order: %v %v %v", got[0].ID(), got[1].ID(), got[2].ID())
	}
	api := got[1]
	if api.Release == nil || api.Release.String() != "flux-system/findster" {
		t.Errorf("release = %v", api.Release)
	}
	if want := []string{"busybox", "oci.crackerjack.net/findster/api:meky"}; len(api.Images) != 2 || api.Images[0] != want[0] || api.Images[1] != want[1] {
		t.Errorf("images = %v (init and container duplicates must collapse)", api.Images)
	}
	if d := api.Running["oci.crackerjack.net/findster/api:meky"]; !slices.Equal(d, []string{"sha256:aa", "sha256:cc"}) {
		t.Errorf("running = %v, want both replicas' digests", d)
	}
	if d := api.Running["busybox"]; !slices.Equal(d, []string{"sha256:bb"}) {
		t.Errorf("busybox running = %v", d)
	}
	if got[0].Release != nil {
		t.Errorf("sts has no release, got %v", got[0].Release)
	}
	if len(got[0].Running) != 0 {
		t.Errorf("a workload without pods must have no running digests: %v", got[0].Running)
	}
}

func TestDigestOf(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/library/busybox@sha256:abc": "sha256:abc",
		"sha256:abc":                           "",
		"":                                     "",
		"x@md5:1":                              "",
	} {
		if got := digestOf(in); got != want {
			t.Errorf("digestOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunningIgnoresTerminalAndStalePods(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "n", Name: "api"},
		Spec: appsv1.DeploymentSpec{Selector: sel, Template: corev1.PodTemplateSpec{Spec: podSpec(
			corev1.Container{Name: "api", Image: "reg/api:new"})}},
	}
	pod := func(name, image, id string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: deploymentPod("n", "api", name),
			Spec:       podSpec(corev1.Container{Name: "api", Image: image}),
			Status: corev1.PodStatus{Phase: phase,
				ContainerStatuses: []corev1.ContainerStatus{{Name: "api", ImageID: id}}},
		}
	}
	cs := fake.NewSimpleClientset(dep,
		pod("a-failed", "reg/api:new", "reg/api@sha256:failed", corev1.PodFailed),
		pod("b-old-template", "reg/api:old", "reg/api@sha256:old", corev1.PodRunning),
		pod("c-current", "reg/api:new", "reg/api@sha256:current", corev1.PodRunning))
	got, err := (&Kube{Client: cs}).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d := got[0].Running["reg/api:new"]; !slices.Equal(d, []string{"sha256:current"}) {
		t.Errorf("running = %v, want sha256:current", d)
	}
}

// deploymentPod is the metadata the Deployment controller gives a pod.
func deploymentPod(ns, deployment, name string) metav1.ObjectMeta {
	return ownedPod(ns, name, "ReplicaSet", deployment+"-5f7d9", map[string]string{
		"app": "api", appsv1.DefaultDeploymentUniqueLabelKey: "5f7d9",
	})
}

func ownedPod(ns, name, kind, ownerName string, labels map[string]string) metav1.ObjectMeta {
	controller := true
	return metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels, OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: kind, Name: ownerName, Controller: &controller},
	}}
}

// Overlapping selectors must not let one workload borrow another's digest.
func TestRunningFollowsOwnerReferencesNotSelectors(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}
	tpl := corev1.PodTemplateSpec{Spec: podSpec(corev1.Container{Name: "api", Image: "reg/api:meky"})}
	meta := metav1.ObjectMeta{Namespace: "n", Name: "api"}
	pod := func(om metav1.ObjectMeta, id string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: om, Spec: tpl.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "api", ImageID: id}}}}
	}
	app := map[string]string{"app": "api"}
	cs := fake.NewSimpleClientset(
		&appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Selector: sel, Template: tpl}},
		&appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Selector: sel, Template: tpl}},
		&appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: sel, Template: tpl}},
		// Sorts first and matches every selector, but nothing here owns it.
		pod(metav1.ObjectMeta{Namespace: "n", Name: "a-bare", Labels: app}, "r@sha256:bare"),
		pod(ownedPod("n", "b-rs", "ReplicaSet", "api", app), "r@sha256:barers"),
		pod(deploymentPod("n", "api", "c-dep"), "r@sha256:dep"),
		pod(ownedPod("n", "d-sts", "StatefulSet", "api", app), "r@sha256:sts"),
		pod(ownedPod("n", "e-ds", "DaemonSet", "api", app), "r@sha256:ds"),
	)
	got, err := (&Kube{Client: cs}).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range got {
		want := map[string]string{"Deployment": "sha256:dep", "StatefulSet": "sha256:sts", "DaemonSet": "sha256:ds"}[w.Kind]
		if d := w.Running["reg/api:meky"]; !slices.Equal(d, []string{want}) {
			t.Errorf("%s running = %q, want %q", w.ID(), d, want)
		}
	}
}

func TestNotAlwaysPulled(t *testing.T) {
	got := notAlwaysPulled(corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "i", Image: "shared", ImagePullPolicy: corev1.PullIfNotPresent}},
		Containers: []corev1.Container{
			{Name: "a", Image: "shared", ImagePullPolicy: corev1.PullAlways},
			{Name: "b", Image: "fresh", ImagePullPolicy: corev1.PullAlways},
			{Name: "c", Image: "never", ImagePullPolicy: corev1.PullNever},
		},
	})
	if !maps.Equal(got, map[string]bool{"shared": true, "never": true}) {
		t.Errorf("got %v", got)
	}
}
