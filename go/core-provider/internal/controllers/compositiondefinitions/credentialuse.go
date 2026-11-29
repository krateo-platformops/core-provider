package compositiondefinitions

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/credentialuse"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
)

// core-provider#402, fix (2): a CompositionDefinition holds the Secret its chart credentials name
// (spec.chart.credentials.passwordRef) for as long as it uses it, with provider-runtime's credential-use
// finalizer (docs/design-credential-use-finalizer.md in provider-runtime v1.22.0). Without it, deleting
// that Secret leaves the live compositions of the definition unable to fetch their chart, and their
// reconciles stall until it is restored. Delete is not affected: #409 made it need neither.
//
// The mode is PerName: the tracker may read and patch only the Secrets a definition names, by
// resourceNames on a ClusterRole that THIS FILE maintains (§13, not a namespaced Role: the namespace
// controller would delete it in a terminating namespace, and the finalizer could then never be removed).

const (
	// CredentialUseIndexNamespace is where provider-runtime keeps the index ConfigMap of this kind's
	// holds. installer creates it (SharedOptions.IndexNamespace, shared.go: an option of the caller, not a
	// constant of provider-runtime). It must outlive every definition: no definition lives in it.
	CredentialUseIndexNamespace = "krateo-credential-use"

	// CredentialUseRoleName names the ClusterRole, and the ClusterRoleBinding, core-provider keeps for
	// its own credential-use grants. Nothing else writes them, and the chart does not ship them.
	CredentialUseRoleName = "core-provider-credential-use"

	// EventReasonCredentialUseUnavailable is the Warning event, on a definition whose chart credentials
	// name a Secret, while credential-use is off for want of the index namespace.
	EventReasonCredentialUseUnavailable = "CredentialUseUnavailable"
)

// CredentialUseDefault is the default of the switch (--credential-use, CORE_PROVIDER_CREDENTIAL_USE): off
// until the hold is proven on a real cluster (#402). Set true to enable. Off, Setup does nothing of
// credential-use: no tracker, no informer, no ClusterRole, no event.
const CredentialUseDefault = false

// CredentialUseFor is Options.CredentialUse for the switch: nil when it is off.
func CredentialUseFor(on bool, indexNamespace, serviceAccount, serviceAccountNamespace string) *CredentialUseOptions {
	if !on {
		return nil
	}
	return &CredentialUseOptions{IndexNamespace: indexNamespace, ServiceAccount: serviceAccount, ServiceAccountNamespace: serviceAccountNamespace}
}

// CredentialUseOptions turn the Secret hold on. nil in Options leaves it off.
type CredentialUseOptions struct {
	// IndexNamespace defaults to CredentialUseIndexNamespace.
	IndexNamespace string
	// ServiceAccount and ServiceAccountNamespace are core-provider's own identity, the subject of the
	// ClusterRoleBinding (POD_SERVICE_ACCOUNT and POD_NAMESPACE in the chart). Required.
	ServiceAccount          string
	ServiceAccountNamespace string

	// Resync is how often the grants are reconciled against the cluster: the names that nothing needs
	// any more are removed, and a name removed by hand is noticed. Default one minute.
	Resync time.Duration
	// GrantWait bounds how long a reconcile waits, after publishing a name, for the API server to
	// authorise it. Default ten seconds.
	GrantWait time.Duration

	// RestConfig is the identity the tracker patches Secrets with. Default: the manager's. Tests only.
	RestConfig *rest.Config
}

func (o *CredentialUseOptions) indexNamespace() string {
	if o.IndexNamespace == "" {
		return CredentialUseIndexNamespace
	}
	return o.IndexNamespace
}

func (o *CredentialUseOptions) resync() time.Duration {
	if o.Resync <= 0 {
		return time.Minute
	}
	return o.Resync
}

func (o *CredentialUseOptions) grantWait() time.Duration {
	if o.GrantWait <= 0 {
		return 10 * time.Second
	}
	return o.GrantWait
}

var (
	definitionGroupKind = compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind.GroupKind()
	secretGVK           = corev1.SchemeGroupVersion.WithKind("Secret")
)

// chartCredentialRefs is every Secret a CompositionDefinition's spec names, as refs. The spec has ONE
// field that names a Secret, spec.chart.credentials.passwordRef; spec.deploy.targetRef names a
// KubernetesTarget, whose kubeconfigRef names a Secret behind another object (a chain, which
// provider-runtime v1.22.0 refuses: credentialuse.ErrChainsNotSupported), so it is not named here.
func chartCredentialRefs(cd *compositiondefinitionsv1alpha1.CompositionDefinition) []credentialuse.Ref {
	if cd == nil || cd.Spec.Chart == nil || cd.Spec.Chart.Credentials == nil {
		return nil
	}
	ref := cd.Spec.Chart.Credentials.PasswordRef
	if ref.Name == "" || ref.Namespace == "" {
		return nil
	}
	return []credentialuse.Ref{credentialuse.SecretRef(ref.Namespace, ref.Name)}
}

// credentialConnecter adds credentialuse's CredentialRefsProvider to a connecter. It is a wrapper, so that
// a core-provider with credential-use off does not implement the interface at all (provider-runtime
// then does nothing: no informer, no annotation, no write).
type credentialConnecter struct {
	reconciler.ExternalConnecter
}

var _ reconciler.CredentialRefsProvider = credentialConnecter{}

func (credentialConnecter) CredentialRefs(mg resource.Managed) ([]credentialuse.Ref, error) {
	cd, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return nil, fmt.Errorf("credential-use: %T is not a CompositionDefinition", mg)
	}
	return chartCredentialRefs(cd), nil
}

// credentialGrants maintains the ClusterRole and ClusterRoleBinding of the Secrets the tracker may patch.
//
// The bound, which is code and nothing else: core-provider's ServiceAccount can create grants beyond its
// own (it must, for blueprint RBAC), so no RBAC rule limits this list. It is, at every moment, the Secrets
// some CompositionDefinition names, plus those still carrying this kind's finalizer or named by an index
// line (credentialgrants_test.go asserts exactly that).
type credentialGrants struct {
	reader client.Reader // live reads: the apiserver, never a cache
	writer client.Client
	authz  kubernetes.Interface
	log    logging.Logger

	subject        rbacv1.Subject
	indexNamespace string
	indexName      string
	prefix         string // this kind's finalizer prefix
	wait           time.Duration

	mu sync.Mutex
	// known are the names the ClusterRole is known to carry, from its last read or write. A name in it
	// costs a reconcile no API call.
	known map[string]bool
	// bound: the ClusterRoleBinding was created or found; Refresh forgets it.
	bound bool
	// authorised are the names the API server has been seen to authorise.
	authorised map[string]bool
	// seen are the namespaces each name was referenced from or indexed in, for the live read that
	// precedes a removal.
	seen map[string]map[string]bool
}

func newCredentialGrants(reader client.Reader, writer client.Client, authz kubernetes.Interface, log logging.Logger, o *CredentialUseOptions) (*credentialGrants, error) {
	prefix, err := credentialuse.FinalizerPrefix(definitionGroupKind)
	if err != nil {
		return nil, err
	}
	if o.ServiceAccount == "" || o.ServiceAccountNamespace == "" {
		return nil, fmt.Errorf("credential-use: core-provider's own ServiceAccount is unknown (POD_SERVICE_ACCOUNT, POD_NAMESPACE): the ClusterRoleBinding cannot name its subject")
	}
	return &credentialGrants{
		reader: reader, writer: writer, authz: authz, log: log,
		subject:        rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: o.ServiceAccount, Namespace: o.ServiceAccountNamespace},
		indexNamespace: o.indexNamespace(),
		indexName:      credentialuse.IndexName(definitionGroupKind),
		prefix:         prefix,
		wait:           o.grantWait(),
		known:          map[string]bool{},
		authorised:     map[string]bool{},
		seen:           map[string]map[string]bool{},
	}, nil
}

// roleRules is the ClusterRole's rules for names: the Secrets by name, and the Namespaces the consent
// gate reads. With no name there is NO Secrets rule: a rule without resourceNames grants every Secret.
func roleRules(names []string) []rbacv1.PolicyRule {
	rules := []rbacv1.PolicyRule{{
		APIGroups: []string{""},
		Resources: []string{"namespaces"},
		Verbs:     []string{"get", "list", "watch"},
	}}
	if len(names) > 0 {
		rules = append(rules, rbacv1.PolicyRule{
			APIGroups:     []string{""},
			Resources:     []string{"secrets"},
			ResourceNames: slices.Clone(names),
			Verbs:         []string{"get", "list", "watch", "patch"},
		})
	}
	return rules
}

// grantedNames are the names of the Secrets rule, sorted.
func grantedNames(role *rbacv1.ClusterRole) []string {
	var out []string
	for _, r := range role.Rules {
		if slices.Contains(r.Resources, "secrets") {
			out = append(out, r.ResourceNames...)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func (g *credentialGrants) binding() *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: CredentialUseRoleName, Labels: map[string]string{"app.kubernetes.io/managed-by": "core-provider"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: CredentialUseRoleName},
		Subjects:   []rbacv1.Subject{g.subject},
	}
}

// ensureObjects creates the ClusterRole and its binding when absent, and returns the role as it is.
func (g *credentialGrants) ensureObjects(ctx context.Context) (*rbacv1.ClusterRole, error) {
	role := &rbacv1.ClusterRole{}
	err := g.reader.Get(ctx, types.NamespacedName{Name: CredentialUseRoleName}, role)
	if kerrors.IsNotFound(err) {
		role = &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: CredentialUseRoleName, Labels: map[string]string{"app.kubernetes.io/managed-by": "core-provider"}},
			Rules:      roleRules(nil),
		}
		if err = g.writer.Create(ctx, role); err != nil && !kerrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("creating ClusterRole %s: %w", CredentialUseRoleName, err)
		}
		if err != nil { // lost a race to another creator: read theirs
			err = g.reader.Get(ctx, types.NamespacedName{Name: CredentialUseRoleName}, role)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("reading ClusterRole %s: %w", CredentialUseRoleName, err)
	}
	if !g.bound {
		if err := g.writer.Create(ctx, g.binding()); err != nil && !kerrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("creating ClusterRoleBinding %s: %w", CredentialUseRoleName, err)
		}
		g.bound = true
	}
	return role, nil
}

func (g *credentialGrants) remember(role *rbacv1.ClusterRole) {
	g.known = map[string]bool{}
	for _, n := range grantedNames(role) {
		g.known[n] = true
	}
}

// Ensure publishes the names refs carry in the ClusterRole, and waits until the API server authorises
// them. It is called BEFORE a pass acquires (the finalizer patch of the hold), so that the first hold of a
// Secret never runs without its grant, which would degrade it (403). A name is only ever added here.
func (g *credentialGrants) Ensure(ctx context.Context, refs []credentialuse.Ref) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var names []string
	for _, r := range refs {
		if r.GroupKind.Kind != "Secret" || r.Name == "" || r.Namespace == "" {
			continue
		}
		if g.seen[r.Name] == nil {
			g.seen[r.Name] = map[string]bool{}
		}
		g.seen[r.Name][r.Namespace] = true
		names = append(names, r.Name)
	}
	var missing []string
	for _, n := range names {
		if !g.known[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		if err := g.publish(ctx, missing); err != nil {
			return err
		}
	}
	for _, r := range refs {
		if r.GroupKind.Kind == "Secret" && r.Name != "" && r.Namespace != "" {
			if err := g.waitAuthorised(ctx, r.Namespace, r.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// publish adds names to the ClusterRole, guarded by its resourceVersion.
func (g *credentialGrants) publish(ctx context.Context, names []string) error {
	for attempt := 0; attempt < 5; attempt++ {
		role, err := g.ensureObjects(ctx)
		if err != nil {
			return err
		}
		g.remember(role)
		want := append(grantedNames(role), names...)
		sort.Strings(want)
		want = slices.Compact(want)
		if slices.Equal(want, grantedNames(role)) {
			return nil
		}
		role.Rules = roleRules(want)
		if err := g.writer.Update(ctx, role); err != nil {
			if kerrors.IsConflict(err) {
				continue
			}
			return fmt.Errorf("granting ClusterRole %s: %w", CredentialUseRoleName, err)
		}
		g.remember(role)
		return nil
	}
	return fmt.Errorf("granting ClusterRole %s: conflicts did not settle", CredentialUseRoleName)
}

// waitAuthorised returns once this process may patch the Secret, or after wait: the pass then runs, and a
// hold that is refused is Degraded for an established definition, as it would be without the wait.
func (g *credentialGrants) waitAuthorised(ctx context.Context, namespace, name string) error {
	key := namespace + "/" + name
	if g.authorised[key] || g.authz == nil {
		return nil
	}
	deadline := time.Now().Add(g.wait)
	for {
		sar := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "patch", Resource: "secrets", Name: name},
		}}
		res, err := g.authz.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
		if err == nil && res.Status.Allowed {
			g.authorised[key] = true
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			g.log.Info("credential-use: the grant for a chart credentials Secret is not authorised yet; the hold may be degraded for this pass",
				"secret", key)
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Prune removes the names nothing needs any more (§11.5, §10.7.1's rule). A name goes only when
//  1. no CompositionDefinition, read live, names it;
//  2. a LIVE read of every Secret of that name it knows a namespace for shows no finalizer of this kind;
//  3. and the index, read live after those reads, has no line for it.
//
// Anything it cannot read keeps the name.
func (g *credentialGrants) Prune(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	role, err := g.ensureObjects(ctx)
	if err != nil {
		return err
	}
	g.remember(role)
	granted := grantedNames(role)
	if len(granted) == 0 {
		return nil
	}

	var defs compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := g.reader.List(ctx, &defs); err != nil {
		return fmt.Errorf("listing CompositionDefinitions: %w", err)
	}
	wanted := map[string]bool{}
	for i := range defs.Items {
		for _, r := range chartCredentialRefs(&defs.Items[i]) {
			wanted[r.Name] = true
			if g.seen[r.Name] == nil {
				g.seen[r.Name] = map[string]bool{}
			}
			g.seen[r.Name][r.Namespace] = true
		}
	}
	var candidates []string
	for _, n := range granted {
		if !wanted[n] {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	lines, err := g.indexLines(ctx)
	if err != nil {
		return err
	}
	for _, id := range lines {
		if g.seen[id.Name] == nil {
			g.seen[id.Name] = map[string]bool{}
		}
		g.seen[id.Name][id.Namespace] = true
	}

	var remove []string
	for _, name := range candidates {
		if g.safeToRevoke(ctx, name) {
			remove = append(remove, name)
		}
	}
	if len(remove) == 0 {
		return nil
	}
	keep := slices.DeleteFunc(slices.Clone(granted), func(n string) bool { return slices.Contains(remove, n) })
	role.Rules = roleRules(keep)
	if err := g.writer.Update(ctx, role); err != nil {
		return fmt.Errorf("revoking from ClusterRole %s: %w", CredentialUseRoleName, err)
	}
	g.remember(role)
	for _, n := range remove {
		delete(g.seen, n)
		for k := range g.authorised {
			if strings.HasSuffix(k, "/"+n) {
				delete(g.authorised, k)
			}
		}
	}
	return nil
}

func (g *credentialGrants) safeToRevoke(ctx context.Context, name string) bool {
	for ns := range g.seen[name] {
		s := &metav1.PartialObjectMetadata{}
		s.SetGroupVersionKind(secretGVK)
		err := g.reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, s)
		switch {
		case kerrors.IsNotFound(err):
		case err != nil:
			return false // unreadable is not absent
		default:
			if slices.ContainsFunc(s.Finalizers, func(f string) bool { return strings.HasPrefix(f, g.prefix) }) {
				return false
			}
		}
	}
	lines, err := g.indexLines(ctx)
	if err != nil {
		return false
	}
	for _, id := range lines {
		if id.Name == name {
			return false
		}
	}
	return true
}

// indexLines reads the index live. An absent index has no lines.
func (g *credentialGrants) indexLines(ctx context.Context) ([]credentialuse.ID, error) {
	cm := &corev1.ConfigMap{}
	err := g.reader.Get(ctx, types.NamespacedName{Namespace: g.indexNamespace, Name: g.indexName}, cm)
	if kerrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the credential-use index %s/%s: %w", g.indexNamespace, g.indexName, err)
	}
	var out []credentialuse.ID
	for _, id := range credentialuse.IndexIDs(cm.Data) {
		if id.Kind == "Secret" && id.Group == "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// Refresh re-reads the ClusterRole, so a name removed by hand is published again by the next reconcile
// that needs it.
func (g *credentialGrants) Refresh(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bound = false
	role, err := g.ensureObjects(ctx)
	if err != nil {
		return err
	}
	g.remember(role)
	return nil
}

// grantsRunnable keeps the grants reconciled: once at the start (so the ClusterRole exists before the first
// hold), then every Resync and whenever a definition's reconcile kicks it. Leader only: the controllers are.
type grantsRunnable struct {
	g        *credentialGrants
	interval time.Duration
	kick     chan struct{}
	log      logging.Logger
}

var _ manager.Runnable = (*grantsRunnable)(nil)

func (r *grantsRunnable) NeedLeaderElection() bool { return true }

func (r *grantsRunnable) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *grantsRunnable) Start(ctx context.Context) error {
	if err := r.g.Refresh(ctx); err != nil {
		r.log.Info("credential-use: cannot create the grants yet", "error", err.Error())
	}
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := r.g.Refresh(ctx); err != nil {
				r.log.Info("credential-use: cannot refresh the grants", "error", err.Error())
			}
		case <-r.kick:
		}
		if err := r.g.Prune(ctx); err != nil {
			r.log.Info("credential-use: cannot prune the grants", "error", err.Error())
		}
	}
}

// credentialGate wraps the CompositionDefinition reconciler. Before the inner pass can acquire (the hold's
// finalizer patch, inside it), the definition's names are published in the ClusterRole: that order is what
// keeps a first hold from being refused.
type credentialGate struct {
	inner  reconcile.Reconciler
	reader client.Reader
	grants *credentialGrants // nil: credential-use is off
	run    *grantsRunnable
	log    logging.Logger

	// unavailable is why credential-use is off, or "".
	unavailable string
	events      events.EventRecorder

	// lastRef is each definition's last ref: a change leaves the old name for Prune.
	lastRef sync.Map // types.NamespacedName -> string
}

func (w *credentialGate) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	err := w.reader.Get(ctx, req.NamespacedName, cd)
	if err != nil && !kerrors.IsNotFound(err) {
		return w.inner.Reconcile(ctx, req)
	}
	found := err == nil
	if found {
		refs := chartCredentialRefs(cd)
		switch {
		case len(refs) == 0:
		case w.grants != nil:
			if gerr := w.grants.Ensure(ctx, refs); gerr != nil {
				w.log.Info("credential-use: cannot publish the grant for the chart credentials Secret", "definition", req.String(), "error", gerr.Error())
			}
		case w.events != nil:
			w.events.Eventf(cd, nil, corev1.EventTypeWarning, EventReasonCredentialUseUnavailable, "Reconcile",
				"credential-use is off: %s; the Secret %s/%s that spec.chart.credentials.passwordRef names is not protected from deletion",
				w.unavailable, refs[0].Namespace, refs[0].Name)
		}
	}
	res, rerr := w.inner.Reconcile(ctx, req)
	if w.run != nil && (!found || cd.DeletionTimestamp != nil || w.refChanged(req.NamespacedName, cd)) {
		w.run.Kick()
	}
	return res, rerr
}

// refChanged records cd's ref and reports whether it differs from the last one seen.
func (w *credentialGate) refChanged(nn types.NamespacedName, cd *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	cur := ""
	if refs := chartCredentialRefs(cd); len(refs) > 0 {
		cur = refs[0].Namespace + "/" + refs[0].Name
	}
	prev, ok := w.lastRef.Swap(nn, cur)
	return ok && prev != cur
}

// credentialUseWiring is what Setup needs from the credential-use setup.
type credentialUseWiring struct {
	connecter func(reconciler.ExternalConnecter) reconciler.ExternalConnecter
	options   []reconciler.ReconcilerOption
	gate      func(inner reconcile.Reconciler, events events.EventRecorder) *credentialGate
}

// newCredentialUse decides, once at startup, whether credential-use is on. It is on when the index namespace
// exists. When it does not, provider-runtime would make the process refuse to start (Track fails with
// "index namespace ... not found: install it (installer release) before enabling PerName", and the manager
// stops): too much for an optional protection of a platform-critical controller. core-provider instead
// leaves credential-use off, says so in the log at startup, and puts a Warning event on every definition
// that names a Secret (EventReasonCredentialUseUnavailable) on each of its passes. It is read once: the
// namespace appearing later needs a restart.
func newCredentialUse(mgr manager.Manager, o *CredentialUseOptions, log logging.Logger) (*credentialUseWiring, error) {
	cfg := mgr.GetConfig()
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ns := o.indexNamespace()
	why := ""
	if _, err := kube.CoreV1().Namespaces().Get(context.Background(), ns, metav1.GetOptions{}); err != nil {
		if !kerrors.IsNotFound(err) {
			return nil, fmt.Errorf("credential-use: reading the index namespace %s: %w", ns, err)
		}
		why = fmt.Sprintf("the index namespace %s does not exist (installer creates it)", ns)
	} else if o.ServiceAccount == "" || o.ServiceAccountNamespace == "" {
		why = "core-provider's own ServiceAccount is unknown (POD_SERVICE_ACCOUNT, POD_NAMESPACE), so the ClusterRoleBinding of its grants cannot name a subject"
	}
	if why != "" {
		log.Info("credential-use is OFF: "+why+"; no Secret that a chart credentials passwordRef names is protected until that is fixed and core-provider restarts", "namespace", ns)
		return &credentialUseWiring{
			connecter: func(c reconciler.ExternalConnecter) reconciler.ExternalConnecter { return c },
			gate: func(inner reconcile.Reconciler, ev events.EventRecorder) *credentialGate {
				return &credentialGate{inner: inner, reader: mgr.GetClient(), log: log, unavailable: why, events: ev}
			},
		}, nil
	}

	trackerCfg := o.RestConfig
	if trackerCfg == nil {
		trackerCfg = cfg
	}
	md, err := metadata.NewForConfig(trackerCfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(trackerCfg)
	if err != nil {
		return nil, err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(trackerCfg)
	if err != nil {
		return nil, err
	}
	shared := credentialuse.NewShared(credentialuse.Clients{
		Metadata:  md,
		Dynamic:   dyn,
		Mapper:    mgr.GetRESTMapper(),
		Discovery: disc.RESTClient(),
		Events:    mgr.GetEventRecorder("credential-use"),
	}, credentialuse.SharedOptions{IndexNamespace: ns})

	grants, err := newCredentialGrants(mgr.GetAPIReader(), mgr.GetClient(), kube, log, o)
	if err != nil {
		return nil, err
	}
	run := &grantsRunnable{g: grants, interval: o.resync(), kick: make(chan struct{}, 1), log: log}
	if err := mgr.Add(run); err != nil {
		return nil, err
	}
	return &credentialUseWiring{
		connecter: func(c reconciler.ExternalConnecter) reconciler.ExternalConnecter { return credentialConnecter{c} },
		options: []reconciler.ReconcilerOption{
			reconciler.WithCredentialUse(credentialuse.KindOptions{Protected: []credentialuse.ProtectedKind{{GVK: secretGVK, Watch: credentialuse.PerName}}}),
			reconciler.WithCredentialUseShared(shared),
		},
		gate: func(inner reconcile.Reconciler, _ events.EventRecorder) *credentialGate {
			return &credentialGate{inner: inner, reader: mgr.GetClient(), grants: grants, run: run, log: log}
		},
	}, nil
}
