//go:build envtest

package deploy

import (
	"context"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// look1108 is what core-provider is told to write; the zero value is the source as shipped.
type look1108 struct{ image, memory, env, label, annotation, podAnnotation, podLabel string }

// written1108 is one Deployment of core-provider and the code that writes it.
type written1108 struct {
	name string
	key  types.NamespacedName
	set  func(look1108) // changes what write renders from
	// write is the production path, as a second pass of the controller calls it.
	write func() error
	// current is Observe's check, "" when it finds nothing to do.
	current func() string
}

// #1108: core-provider replaces a Deployment as a whole. On a real API server, with the writes of
// Kubernetes' deployment controller played beside it, a write that changes nothing of core-provider's own
// must store nothing, and every change of its own must arrive, a dropped key included.
func TestDeploymentWritesEnvtest(t *testing.T) {
	t.Attr("okf-feature", "controller-pools")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	kube, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	ctx := contractCtx()
	for _, ns := range []string{"krateo-system", "tenant-a", "creds"} {
		if err := kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	playing, stop := context.WithCancel(ctx)
	played := make(chan struct{})
	go func() { defer close(played); playRevisions(playing, kube) }()
	t.Cleanup(func() { stop(); <-played })

	for _, w := range []written1108{dedicated1108(t, ctx, kube, dyn, memory.NewMemCacheClient(kubernetes.NewForConfigOrDie(cfg).Discovery())), pool1108(t, ctx, kube, dyn), copy1108(t, ctx, kube, dyn)} {
		t.Run(w.name, func(t *testing.T) { w.check(t, ctx, kube) })
	}
}

func (w written1108) check(t *testing.T, ctx context.Context, kube client.Client) {
	do := func(what string) *appsv1.Deployment {
		t.Helper()
		start := time.Now()
		if err := w.write(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		// Deploy waits for a ready Deployment by a watch: a write that stores nothing must not leave it
		// waiting for an event.
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%s took %s", what, d)
		}
		return settled1108(t, ctx, kube, w.key)
	}
	quiet := func(what string, before *appsv1.Deployment) {
		t.Helper()
		if why := w.current(); why != "" {
			t.Errorf("%s: Observe still sees a difference: %s", what, why)
		}
		for range 2 {
			after := do(what + ", written again")
			if after.ResourceVersion != before.ResourceVersion || after.Generation != before.Generation {
				t.Errorf("%s: an identical write moved resourceVersion %s -> %s, generation %d -> %d", what,
					before.ResourceVersion, after.ResourceVersion, before.Generation, after.Generation)
			}
			before = after
		}
	}

	w.set(look1108{})
	shipped := do("the first write")
	if shipped.Annotations[revisionAnnotation] == "" {
		t.Fatal("control: no revision annotation, so nothing here plays Kubernetes")
	}
	quiet("as shipped", shipped)

	// Somebody else's keys, `kubectl rollout restart`'s among them.
	const theirs, restartedAt = "example.org/theirs", "kubectl.kubernetes.io/restartedAt"
	edited := shipped.DeepCopy()
	for _, m := range []*metav1.ObjectMeta{&edited.ObjectMeta, &edited.Spec.Template.ObjectMeta} {
		metav1.SetMetaDataAnnotation(m, theirs, "1")
		metav1.SetMetaDataLabel(m, theirs, "1")
	}
	metav1.SetMetaDataAnnotation(&edited.Spec.Template.ObjectMeta, restartedAt, "2026-01-01T00:00:00Z")
	if err := kube.Patch(ctx, edited, client.MergeFrom(shipped), client.FieldOwner("kubectl")); err != nil {
		t.Fatal(err)
	}
	keeps := func(what string, d *appsv1.Deployment) {
		t.Helper()
		for at, m := range map[string]metav1.ObjectMeta{"Deployment": d.ObjectMeta, "pod template": d.Spec.Template.ObjectMeta} {
			if m.Annotations[theirs] != "1" || m.Labels[theirs] != "1" {
				t.Errorf("%s: the %s lost another writer's key: annotations %v labels %v", what, at, m.Annotations, m.Labels)
			}
		}
		if d.Spec.Template.Annotations[restartedAt] == "" {
			t.Errorf("%s: restartedAt is gone, which restarts the pods again", what)
		}
	}
	first := do("the write after somebody's edit")
	keeps("after somebody's edit", first)
	quiet("after somebody's edit", first)

	const ours = "example.org/ours"
	for _, c := range []struct {
		what string
		look look1108
		has  func(*appsv1.Deployment) bool
	}{
		{"image", look1108{image: "example.org/other:9"}, func(d *appsv1.Deployment) bool {
			return d.Spec.Template.Spec.Containers[0].Image == "example.org/other:9"
		}},
		{"memory", look1108{memory: "2345Mi"}, func(d *appsv1.Deployment) bool {
			return d.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().String() == "2345Mi"
		}},
		{"environment", look1108{env: "OURS_1108"}, func(d *appsv1.Deployment) bool {
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				if e.Name == "OURS_1108" {
					return true
				}
			}
			return false
		}},
		{"label", look1108{label: ours}, func(d *appsv1.Deployment) bool { return d.Labels[ours] == "1" }},
		{"annotation", look1108{annotation: ours}, func(d *appsv1.Deployment) bool { return d.Annotations[ours] == "1" }},
		{"pod annotation", look1108{podAnnotation: ours}, func(d *appsv1.Deployment) bool { return d.Spec.Template.Annotations[ours] == "1" }},
		{"pod label", look1108{podLabel: ours}, func(d *appsv1.Deployment) bool { return d.Spec.Template.Labels[ours] == "1" }},
	} {
		w.set(c.look)
		with := do("a new " + c.what)
		if !c.has(with) {
			t.Errorf("a new %s did not arrive", c.what)
		}
		keeps("a new "+c.what, with)
		quiet("a new "+c.what, with)
		w.set(look1108{})
		without := do("the " + c.what + " taken back")
		if c.has(without) {
			t.Errorf("the %s that core-provider no longer sets is still there", c.what)
		}
		keeps("the "+c.what+" taken back", without)
	}

	// Without managedFields nobody is known to have set a key, and only Kubernetes' own is kept.
	bare := settled1108(t, ctx, kube, w.key)
	if err := kube.Patch(ctx, bare, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"managedFields":[{}]}}`))); err != nil {
		t.Fatal(err)
	}
	after := do("the write without managedFields")
	if after.Annotations[revisionAnnotation] == "" || after.Annotations[theirs] != "" {
		t.Errorf("without managedFields: annotations %v, want the revision and not %s", after.Annotations, theirs)
	}
	quiet("without managedFields", after)
}

// playRevisions is what Kubernetes' deployment controller does to a Deployment's metadata and status:
// through the status subresource it puts the revision annotation back, and reports the rollout as done.
func playRevisions(ctx context.Context, kube client.Client) {
	for ctx.Err() == nil {
		time.Sleep(30 * time.Millisecond)
		var all appsv1.DeploymentList
		if kube.List(ctx, &all) != nil {
			continue
		}
		for i := range all.Items {
			d := &all.Items[i]
			if played1108(d) {
				continue
			}
			metav1.SetMetaDataAnnotation(&d.ObjectMeta, revisionAnnotation, "1")
			n := *d.Spec.Replicas
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
				Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "test"}}}
			_ = kube.Status().Update(ctx, d, client.FieldOwner("kube-controller-manager")) // a conflict is tried again
		}
	}
}

func played1108(d *appsv1.Deployment) bool {
	return d.Annotations[revisionAnnotation] != "" && d.Status.ObservedGeneration == d.Generation && d.Status.ReadyReplicas == *d.Spec.Replicas
}

func settled1108(t *testing.T, ctx context.Context, kube client.Client, key types.NamespacedName) *appsv1.Deployment {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		d := &appsv1.Deployment{}
		if err := kube.Get(ctx, key, d); err != nil {
			t.Fatal(err)
		}
		if played1108(d) {
			return d
		}
	}
	t.Fatal("the Deployment did not settle")
	return nil
}

// template1108 rewrites a mounted Deployment template (and the file its memory comes from) for a look.
func template1108(t *testing.T, path, sizing string) func(look1108) {
	t.Helper()
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	put := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shipped, size := read(path), ""
	if sizing != "" {
		size = read(sizing)
	}
	return func(l look1108) {
		t.Helper()
		body := shipped
		sub := func(re, with string) {
			t.Helper()
			r := regexp.MustCompile(re)
			at := r.FindStringSubmatchIndex(body)
			if at == nil {
				t.Fatalf("the shipped template has no %q", re)
			}
			body = body[:at[0]] + string(r.ExpandString(nil, with, body, at)) + body[at[1]:]
		}
		if l.image != "" {
			sub(`( image:) .*`, `$1 `+l.image)
		}
		if l.env != "" {
			sub(`(?m)^( *)- name: POD_NAME$`, "$1- {name: "+l.env+", value: x}\n$0")
		}
		if l.label != "" {
			sub(`(?m)^    app\.kubernetes\.io/part-of: krateo$`, "$0\n    "+l.label+`: "1"`)
		}
		if l.annotation != "" {
			sub(`(?m)^metadata:$`, "$0\n  annotations:\n    "+l.annotation+`: "1"`)
		}
		if l.podAnnotation != "" {
			sub(`(?m)^        krateo\.io/config-checksum: .*$`, "$0\n        "+l.podAnnotation+`: "1"`)
		}
		if l.podLabel != "" {
			sub(`(?m)^        app\.kubernetes\.io/part-of: krateo$`, "$0\n        "+l.podLabel+`: "1"`)
		}
		s := size
		if l.memory != "" {
			in := &body // a controller's resources are in its template, a pool's in the sizing file
			if sizing != "" {
				in = &s
			}
			re := regexp.MustCompile(`("memory": ?)"[^"]*"`)
			if !re.MatchString(*in) {
				t.Fatal("no memory to change")
			}
			*in = re.ReplaceAllString(*in, `$1"`+l.memory+`"`)
		}
		if sizing != "" {
			put(sizing, s)
		}
		put(path, body)
	}
}

func dedicated1108(t *testing.T, ctx context.Context, kube client.Client, dyn dynamic.Interface, disc discovery.CachedDiscoveryInterface) written1108 {
	t.Helper()
	opts := contractDeployOptions(mountShipped(t, nil), nil)
	opts.DynClient, opts.HubDynClient, opts.KubeClient, opts.DiscoveryClient, opts.DryRunServer = dyn, dyn, kube, disc, false
	var err error
	if opts.AuthnSupport, err = AuthnMappingSupport(ctx, dyn); err != nil {
		t.Fatal(err)
	}
	digest := ""
	return written1108{
		name: "a dedicated controller", key: ControllerDeploymentKey(opts.ControllerNamespace, opts.GVR),
		set: template1108(t, opts.DeploymentTemplatePath, ""),
		write: func() (err error) {
			digest, err = Deploy(ctx, kube, opts)
			return err
		},
		current: func() string { // the two comparisons of Observe
			dry := opts
			dry.DryRunServer = true
			rendered, err := Deploy(ctx, kube, dry)
			if err != nil {
				return err.Error()
			}
			deployed, err := Lookup(ctx, kube, opts)
			if err != nil {
				return err.Error()
			}
			if rendered != digest || deployed != digest {
				return "digest recorded " + digest + ", rendered " + rendered + ", deployed " + deployed
			}
			return ""
		},
	}
}

func pool1108(t *testing.T, ctx context.Context, kube client.Client, dyn dynamic.Interface) written1108 {
	t.Helper()
	const pool, ns = "quiet", "krateo-system"
	manifests := renderShippedChart(t, nil)
	opts := PoolOptions{Namespace: ns, DynClient: dyn, KubeClient: kube, Assets: PoolAssets{
		SizingPath:             mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-sizing.json"),
		ConfigmapTemplatePath:  mountedTemplate(t, manifests, "cdc-configmap.yaml", "pool-configmap.yaml"),
		DeploymentTemplatePath: mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-deployment.yaml"),
		AuthnURL:               "http://authn",
	}}
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "pages"}
	if err := kube.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: MemberEnvConfigMapName(gvr), Namespace: ns, Labels: map[string]string{PoolLabel: pool}},
		Data:       map[string]string{memberKeyGroup: gvr.Group, memberKeyVersion: gvr.Version, memberKeyResource: gvr.Resource},
	}); err != nil {
		t.Fatal(err)
	}
	return written1108{
		name: "a controller pool", key: types.NamespacedName{Namespace: ns, Name: PoolNames(pool).Workload},
		set:   template1108(t, opts.Assets.DeploymentTemplatePath, opts.Assets.SizingPath),
		write: func() error { return EnsurePool(ctx, opts, pool) },
		current: func() string {
			why, err := PoolDrift(ctx, opts, pool, gvr)
			if err != nil {
				return err.Error()
			}
			return why
		},
	}
}

// copy1108 is the chart-inspector a management cluster copies to a remote target.
func copy1108(t *testing.T, ctx context.Context, kube client.Client, dyn dynamic.Interface) written1108 {
	t.Helper()
	coords := ChartInspectorCoords{Name: "ci", Namespace: "ci-1108", Port: 8081}
	meta := metav1.ObjectMeta{Namespace: coords.Namespace, Name: coords.Name}
	one, app := int32(1), map[string]string{"app": "ci"}
	shipped := &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{
		Replicas: &one, Selector: &metav1.LabelSelector{MatchLabels: app},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: app}, Spec: corev1.PodSpec{
			ServiceAccountName: coords.Name, Containers: []corev1.Container{{Name: "ci", Image: "example.org/ci:1"}}}}}}
	shipped.Annotations = map[string]string{revisionAnnotation: "7"} // the management cluster's own
	hub := clientfake.NewClientBuilder().WithObjects(shipped.DeepCopy(), &corev1.ServiceAccount{ObjectMeta: meta},
		&corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: coords.Port}}, Selector: app}}).Build()
	key := types.NamespacedName(client.ObjectKeyFromObject(shipped))
	return written1108{
		name: "a copy on a remote target", key: key,
		set: func(l look1108) {
			t.Helper()
			var live appsv1.Deployment
			if err := hub.Get(ctx, key, &live); err != nil {
				t.Fatal(err)
			}
			d := shipped.DeepCopy()
			d.ResourceVersion = live.ResourceVersion
			c := &d.Spec.Template.Spec.Containers[0]
			if l.image != "" {
				c.Image = l.image
			}
			if l.memory != "" {
				c.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(l.memory)}
			}
			if l.env != "" {
				c.Env = []corev1.EnvVar{{Name: l.env, Value: "x"}}
			}
			if l.label != "" {
				metav1.SetMetaDataLabel(&d.ObjectMeta, l.label, "1")
			}
			if l.annotation != "" {
				metav1.SetMetaDataAnnotation(&d.ObjectMeta, l.annotation, "1")
			}
			if l.podAnnotation != "" {
				metav1.SetMetaDataAnnotation(&d.Spec.Template.ObjectMeta, l.podAnnotation, "1")
			}
			if l.podLabel != "" {
				metav1.SetMetaDataLabel(&d.Spec.Template.ObjectMeta, l.podLabel, "1")
			}
			if err := hub.Update(ctx, d); err != nil {
				t.Fatal(err)
			}
		},
		write:   func() error { return ProjectChartInspector(ctx, hub, kube, dyn, coords, "hub-1108") },
		current: func() string { return "" }, // nothing compares it: each pass writes it
	}
}
