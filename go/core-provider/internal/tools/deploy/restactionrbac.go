package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"sync"

	"github.com/krateo-platformops/core-provider/internal/tools/authn"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	hasher "github.com/krateo-platformops/plumbing/kubeutil/hasher"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	authnOnce sync.Once
	authnInst *authn.Client
)

// AuthnTokenPath is the projected token file core-provider presents to authn; empty is
// authn.DefaultTokenPath, the path the chart mounts. A variable so a test can exchange a token against
// a fake authn.
var AuthnTokenPath string

// authnClientFor returns a process-wide authn client for the given URL. It is a singleton so the
// issued JWT is cached across reconciles (the exchange is amortised), mirroring how the CDC holds a
// long-lived authn client. The authn URL is stable (env-driven), so the first-seen URL wins.
func authnClientFor(server string) *authn.Client {
	authnOnce.Do(func() { authnInst = authn.New(server, AuthnTokenPath) })
	return authnInst
}

// When a CompositionDefinition declares an apiRef, the referenced RESTAction is resolved by
// snowplow under the per-composition group krateo:cdc:<resource>-<apiVersion>. This file generates
// the RBAC that authorizes that group's in-cluster reads, by asking snowplow's dispatch-free
// GET /rbac which reads the RESTAction would need (snowplow PR #44), then granting exactly those
// rows — per-row verbs, never "*". It mirrors the authn ServiceAccount mapping lifecycle
// (apply+hash on deploy, deterministic digest contribution, delete on undeploy).
//
// Phase 1: a single cluster-scoped ClusterRole + binding per composition (fixed name), so the
// lifecycle keys off one object pair. Per-namespace Roles are a Phase 3 refinement.
// Design: docs/design/apiref-rbac-generation.md.

const restActionRBACSuffix = "-restaction"

func restActionRBACName(controller string) string { return controller + restActionRBACSuffix }

// restActionRBACNameOf names the apiRef RBAC of opts' Kind x version: <resource>-<version>-restaction,
// which for a dedicated controller is its ServiceAccount's name, and is what Undeploy removes. In a pool
// the ServiceAccount, and so the GROUP bound below, is every member's, so a name derived from it would
// be one ClusterRole that each member's own read-set replaces in turn: every other member's reads go,
// each member's digest sees the others', and they redeploy one another for ever.
func restActionRBACNameOf(opts DeployOptions) string {
	return restActionRBACName(resourceNamer(opts.GVR.Resource, opts.GVR.Version))
}

// decodeExtras parses the JSON-serialized apiRef.extras into the map the /rbac client expects.
func decodeExtras(s string) (map[string]any, error) {
	if s == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("decoding apiRef extras: %w", err)
	}
	return m, nil
}

// restActionReadSet calls snowplow GET /rbac for the declared apiRef. Returns (nil, nil) without an
// apiRef. A failure is a *restactionrbac.Error naming its cause, so the caller can report it.
func restActionReadSet(ctx context.Context, opts DeployOptions) ([]restactionrbac.Resource, error) {
	if opts.ApiRefName == "" {
		return nil, nil
	}
	if opts.SnowplowURL == "" {
		return nil, restactionrbac.NotConfigured()
	}
	extras, err := decodeExtras(opts.ApiRefExtras)
	if err != nil {
		return nil, err
	}
	return ApiRefInspector(opts.SnowplowURL, opts.AuthnURL).Inspect(ctx, restactionrbac.Params{
		APIRefName:      opts.ApiRefName,
		APIRefNamespace: opts.ApiRefNamespace,
		Extras:          extras,
	})
}

// ApiRefInspector is the client for snowplow's GET /rbac.
//
// snowplow's /rbac is gated by the same JWT middleware as /call: authenticate with an authn-issued
// service JWT (core-provider presents its own projected SA token to authn), mirroring how the CDC
// reaches snowplow for apiRef resolution. Without an authn URL the request is unauthenticated and
// snowplow answers 401.
func ApiRefInspector(snowplowURL, authnURL string) *restactionrbac.Client {
	cli := restactionrbac.New(snowplowURL)
	if authnURL != "" {
		signIn := authnClientFor(authnURL)
		cli = cli.WithToken(signIn.Token).WithRejected(signIn.Rejected)
	}
	return cli
}

// hashRestActionRBACObjects contributes the ClusterRole + binding to the digest with the same
// fields installRBACResources/lookupRBACResources use, so Deploy (rendered) and Lookup (live)
// agree when in sync.
func hashRestActionRBACObjects(cr *rbacv1.ClusterRole, crb *rbacv1.ClusterRoleBinding, hsh *hasher.ObjectHash) error {
	if err := hsh.SumHash(cr.Name, cr.Namespace, cr.Rules); err != nil {
		return fmt.Errorf("hashing apiRef ClusterRole: %w", err)
	}
	if err := hsh.SumHash(crb.Name, crb.Namespace, crb.Subjects, crb.RoleRef); err != nil {
		return fmt.Errorf("hashing apiRef ClusterRoleBinding: %w", err)
	}
	return nil
}

// applyRestActionRBAC resolves the apiRef read-set and grants it to the per-composition group via a
// ClusterRole + binding, applying and hashing them. No-op without apiRef. Returns
// the read-set failure before anything is written, so RBAC is never partial. In dry-run the apply is
// a server dry-run (applyOpts); the digest still
// reflects the generated objects.
func applyRestActionRBAC(ctx context.Context, dyn dynamic.Interface, opts DeployOptions, saName string, hsh *hasher.ObjectHash, applyOpts kubecli.ApplyOptions) error {
	if opts.ApiRefName == "" {
		return nil
	}
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())

	readSet, err := restActionReadSet(ctx, opts)
	if err != nil {
		return err
	}

	// Before executing the RESTAction's api steps, snowplow reads the RESTAction OBJECT itself under
	// the per-composition group identity — but /rbac's read-set only covers the api steps' targets,
	// not the RESTAction. Without a `get restactions` grant the resolve 403s ("cannot get
	// restactions.templates.krateo.io"). Add it explicitly so the group can read what it resolves.
	readSet = append(readSet, restactionrbac.Resource{
		Group:    "templates.krateo.io",
		Resource: "restactions",
		Verb:     "get",
	})

	// Non-read rows are refused by the generator (#149): a userAccessFilter asks "may this user do
	// X?", and copying its verb into a Role would answer that by GRANTING X to the group being
	// asked about. Surface what was refused so an author can see why a picker's check produced no
	// grant — resource and verb only, never a user identity.
	if d := restactionrbac.NonGrantable(readSet); d.Count > 0 {
		log.Info("apiRef RBAC: refused non-read rows from the read-set; a userAccessFilter check is not a grant",
			"count", d.Count, "rows", d.Resources)
	}

	var cr *rbacv1.ClusterRole
	var crb *rbacv1.ClusterRoleBinding
	if opts.ApiRefPerNamespace {
		// A local definition (#691): the ClusterRole holds the cluster-scoped reads and the rows whose
		// namespace no composition can resolve. A read a composition's extras place in a namespace is
		// a Role there, applied by ApplyApiRefRoles, never a rule here.
		composed := restactionrbac.Compose(readSet, opts.ApiRefCompositions, cdcGroup(saName), restActionRBACNameOf(opts))
		cr, crb = composed.ClusterRole, composed.ClusterRoleBinding
		if opts.ApiRefKeepClusterRules && cr != nil {
			live, err := dyn.Resource(clusterRoleGVR).Get(ctx, cr.Name, metav1.GetOptions{})
			switch {
			case err == nil:
				var cur rbacv1.ClusterRole
				if runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, &cur) == nil {
					cr.Rules = unionRules(cur.Rules, cr.Rules)
				}
			case !apierrors.IsNotFound(err):
				return fmt.Errorf("reading the apiRef ClusterRole to keep its rules: %w", err)
			}
		}
	} else {
		// A remote definition keeps the single ClusterRole: its compositions live on a cluster this
		// path does not watch.
		cr, crb = restactionrbac.GenerateClusterScoped(readSet, cdcGroup(saName), restActionRBACNameOf(opts))
	}
	return applyClusterPair(ctx, dyn, opts, cr, crb, hsh, applyOpts)
}

// applyClusterPair applies the rendered ClusterRole and binding, or, when nothing is to be granted
// cluster-wide, settles what an earlier release left there (see settleEmptyClusterPair).
func applyClusterPair(ctx context.Context, dyn dynamic.Interface, opts DeployOptions, cr *rbacv1.ClusterRole, crb *rbacv1.ClusterRoleBinding,
	hsh *hasher.ObjectHash, applyOpts kubecli.ApplyOptions) error {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	if (cr == nil || crb == nil) && opts.ApiRefPerNamespace {
		return settleEmptyClusterPair(ctx, dyn, opts, hsh, applyOpts)
	}
	if cr == nil || crb == nil {
		// Every row was non-read, so there is nothing to grant. Emitting a binding to an empty role
		// would read as an intended grant someone had broken.
		log.Info("apiRef RBAC: no grantable rows in the read-set; no ClusterRole emitted", "name", restActionRBACNameOf(opts))
		return nil
	}

	if _, err := applyRecorded(ctx, dyn, clusterRoleGVR, "ClusterRole", auditrec.ActionRBACApply, cr, applyOpts); err != nil {
		log.Error(err, "installing apiRef ClusterRole", "name", cr.Name)
		return fmt.Errorf("installing apiRef ClusterRole: %w", err)
	}
	if _, err := applyRecorded(ctx, dyn, clusterRoleBindingGVR, "ClusterRoleBinding", auditrec.ActionRBACApply, crb, applyOpts); err != nil {
		log.Error(err, "installing apiRef ClusterRoleBinding", "name", crb.Name)
		return fmt.Errorf("installing apiRef ClusterRoleBinding: %w", err)
	}
	log.Debug("apiRef RBAC successfully installed", "name", cr.Name, "rules", len(cr.Rules))

	return hashRestActionRBACObjects(cr, crb, hsh)
}

// lookupRestActionRBAC contributes the LIVE apiRef ClusterRole + binding to the digest, mirroring
// lookupRBACResources: a not-found object hashes as empty, so a deleted/missing grant shows as
// drift. No-op without apiRef. Unlike Deploy, it makes no snowplow call.
func lookupRestActionRBAC(ctx context.Context, kube client.Client, opts DeployOptions, hsh *hasher.ObjectHash) error {
	if opts.ApiRefName == "" {
		return nil
	}
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	name := restActionRBACNameOf(opts)

	cr := &rbacv1.ClusterRole{}
	if err := kube.Get(ctx, client.ObjectKey{Name: name}, cr); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("fetching apiRef ClusterRole: %w", err)
		}
		log.Debug("apiRef ClusterRole not found", "name", name)
		cr = &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	crb := &rbacv1.ClusterRoleBinding{}
	if err := kube.Get(ctx, client.ObjectKey{Name: name}, crb); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("fetching apiRef ClusterRoleBinding: %w", err)
		}
		crb = &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	return hashRestActionRBACObjects(cr, crb, hsh)
}

// deleteRestActionRBAC removes the apiRef ClusterRole + binding on undeploy. Not-found / no-CRD is
// tolerated so it never blocks teardown.
func deleteRestActionRBAC(ctx context.Context, kube client.Client, saName string) error {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	name := restActionRBACName(saName)

	for _, obj := range []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
	} {
		if err := kube.Delete(ctx, obj); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				continue
			}
			log.Error(err, "deleting apiRef RBAC", "name", name)
			return fmt.Errorf("deleting apiRef RBAC: %w", err)
		}
	}
	log.Debug("apiRef RBAC deleted", "name", name)
	return nil
}

// settleEmptyClusterPair is the per-namespace path with NO cluster-wide row at all: every read resolved
// to a namespace, so nothing belongs in a ClusterRole (#691). What an earlier release wrote there
// (GenerateClusterScoped granted every read, namespaced ones included, cluster-wide) must not survive
// beside the Roles, so it is deleted; a bare return would leave that grant in place for good.
//
// While some composition is unresolved (opts.ApiRefKeepClusterRules) what the ClusterRole holds may be
// its: it is left exactly as it is. A deletion that fails for any reason but not-found is an error,
// never "assume gone". The digest then reads what Lookup will read (an absent pair hashes as empty
// objects of that name), so a deleted grant is a change in the digest, not a no-op. A dry run deletes
// nothing and hashes the same.
func settleEmptyClusterPair(ctx context.Context, dyn dynamic.Interface, opts DeployOptions, hsh *hasher.ObjectHash, applyOpts kubecli.ApplyOptions) error {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	name := restActionRBACNameOf(opts)
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}

	if opts.ApiRefKeepClusterRules {
		for _, k := range []struct {
			gvr schema.GroupVersionResource
			obj client.Object
		}{{clusterRoleGVR, cr}, {clusterRoleBindingGVR, crb}} {
			if err := kubecli.Get(ctx, dyn, k.gvr, k.obj); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("reading the apiRef ClusterRole pair to keep it: %w", err)
			}
		}
		log.Info("apiRef RBAC: a composition is unresolved; the ClusterRole is kept as it is", "name", name)
		return hashRestActionRBACObjects(cr, crb, hsh)
	}

	un := kubecli.UninstallOptions{DryRun: applyOpts.DryRun}
	if _, err := uninstallRecorded(ctx, dyn, clusterRoleBindingGVR, "ClusterRoleBinding", auditrec.ActionRBACDelete, crb, un); err != nil {
		return fmt.Errorf("deleting the apiRef ClusterRoleBinding: %w", err)
	}
	if _, err := uninstallRecorded(ctx, dyn, clusterRoleGVR, "ClusterRole", auditrec.ActionRBACDelete, cr, un); err != nil {
		return fmt.Errorf("deleting the apiRef ClusterRole: %w", err)
	}
	log.Info("apiRef RBAC: no cluster-wide row; the ClusterRole and its binding are removed", "name", name)
	return hashRestActionRBACObjects(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}, hsh)
}
