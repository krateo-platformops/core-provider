// Package spokerbac loads the documented remote-target ClusterRole (docs/how-to/remote-target-rbac.yaml)
// and turns it into a real identity on an apiserver, so a test can run core-provider's own spoke paths
// as that identity and see whether the apiserver refuses any call.
//
// It exists to keep the documented role honest: the role was once copied into an acceptance run, and it
// lacked create/update on composition.krateo.io because the document predates the compositionmirror.
// Only tests import this package.
package spokerbac

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// here is this source file's directory, so paths do not depend on the caller's working directory.
func here() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(file)
}

// DocsRole loads the documented role, docs/how-to/remote-target-rbac.yaml, from the repository root.
func DocsRole() (*rbacv1.ClusterRole, error) {
	return LoadRole(filepath.Join(here(), "..", "..", "..", "..", "..", "docs", "how-to", "remote-target-rbac.yaml"))
}

// OldRole loads the role as documented at 2.13.159, kept as the control: it must produce the Forbidden
// the S10 run hit.
func OldRole() (*rbacv1.ClusterRole, error) {
	return LoadRole(filepath.Join(here(), "testdata", "remote-target-rbac-2.13.159.yaml"))
}

// LoadRole reads a ClusterRole from a YAML file.
func LoadRole(path string) (*rbacv1.ClusterRole, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.UnmarshalStrict(b, role); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if role.Kind != "ClusterRole" || len(role.Rules) == 0 {
		return nil, fmt.Errorf("%s: not a ClusterRole with rules", path)
	}
	return role, nil
}

// Without returns a copy of role with verb removed from every rule that names group and resource.
// It reports how many rules changed, so a mutant that matched nothing is not mistaken for a mutant that
// survived.
func Without(role *rbacv1.ClusterRole, group, resource, verb string) (*rbacv1.ClusterRole, int) {
	out := role.DeepCopy()
	changed := 0
	for i := range out.Rules {
		r := &out.Rules[i]
		if !contains(r.APIGroups, group) || !contains(r.Resources, resource) {
			continue
		}
		var keep []string
		for _, v := range r.Verbs {
			if v == verb {
				changed++
				continue
			}
			keep = append(keep, v)
		}
		r.Verbs = keep
	}
	// A rule left with no verb is not a valid rule: drop it.
	rules := out.Rules[:0]
	for _, r := range out.Rules {
		if len(r.Verbs) > 0 {
			rules = append(rules, r)
		}
	}
	out.Rules = rules
	return out, changed
}

// Grants reports whether some rule of role grants verb on group/resource (a "*" in the rule matches).
func Grants(role *rbacv1.ClusterRole, group, resource, verb string) bool {
	for _, r := range role.Rules {
		if (contains(r.APIGroups, group) || contains(r.APIGroups, "*")) &&
			(contains(r.Resources, resource) || contains(r.Resources, "*")) &&
			(contains(r.Verbs, verb) || contains(r.Verbs, "*")) {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Identity is the ServiceAccount a spoke client acts as.
type Identity struct {
	Namespace, Name string
}

// User is the username the apiserver sees.
func (i Identity) User() string { return "system:serviceaccount:" + i.Namespace + ":" + i.Name }

// Install creates role, a ServiceAccount and a ClusterRoleBinding with admin, and returns a rest.Config
// that impersonates the ServiceAccount: every request through it is authorized by RBAC as that identity.
// The role is renamed to name so several mutants can coexist on one apiserver. It waits until the
// apiserver's authorizer has seen the binding.
func Install(ctx context.Context, admin client.Client, adminCfg *rest.Config, role *rbacv1.ClusterRole, name string) (*rest.Config, error) {
	id := Identity{Namespace: "kube-system", Name: name}
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: role.Rules}
	if err := admin.Create(ctx, cr); err != nil {
		return nil, fmt.Errorf("creating ClusterRole %s: %w", name, err)
	}
	if err := admin.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: id.Namespace, Name: id.Name}}); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	if err := admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: id.Namespace, Name: id.Name}},
	}); err != nil {
		return nil, err
	}
	cfg := rest.CopyConfig(adminCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: id.User()}
	cfg.QPS, cfg.Burst = 200, 400

	// The binding is visible to the authorizer after a short delay. Wait on a rule the role certainly
	// has (its first verb on its first named resource) rather than sleeping.
	if len(role.Rules) > 0 && len(role.Rules[0].Verbs) > 0 && len(role.Rules[0].Resources) > 0 {
		r := role.Rules[0]
		sar := &authzv1.SubjectAccessReview{Spec: authzv1.SubjectAccessReviewSpec{
			User: id.User(),
			ResourceAttributes: &authzv1.ResourceAttributes{
				Group: r.APIGroups[0], Resource: r.Resources[0], Verb: r.Verbs[0],
			},
		}}
		deadline := time.Now().Add(30 * time.Second)
		for {
			s := sar.DeepCopy()
			if err := admin.Create(ctx, s); err == nil && s.Status.Allowed {
				break
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("the authorizer never granted %s %s to %s", r.Verbs[0], r.Resources[0], id.User())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return cfg, nil
}
