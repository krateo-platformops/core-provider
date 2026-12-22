package kubernetestargets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A target kubeconfig whose user delegates its credential to a plugin is refused with
// CredentialsNotExplicit, and the plugin is never started: the script would leave a marker file.
func TestReconcile_CredentialsNotExplicit(t *testing.T) {
	t.Attr("okf-feature", "target-credentials-explicit")
	for _, userBody := range []string{"exec", "auth-provider", "tokenFile"} {
		t.Run(userBody, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "ran")
			script := filepath.Join(dir, "plugin.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			user := fmt.Sprintf("    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: %s\n      interactiveMode: Never\n", script)
			if userBody == "auth-provider" {
				user = fmt.Sprintf("    auth-provider:\n      name: gcp\n      config:\n        cmd-path: %s\n", script)
			}
			if userBody == "tokenFile" {
				user = "    tokenFile: " + script + "\n"
			}
			kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: s\n  cluster:\n    server: https://127.0.0.1:1\n    insecure-skip-tls-verify: true\n" +
				"contexts:\n- name: s\n  context:\n    cluster: s\n    user: u\ncurrent-context: s\nusers:\n- name: u\n  user:\n" + user

			kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
				ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
				Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
					KubeconfigRef: rtv1.SecretKeySelector{
						Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"},
						Key:       "kubeconfig",
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
				WithObjects(kt, hubNamespace(), secretWith(map[string][]byte{"kubeconfig": []byte(kc)})).
				WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
			r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
			res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}})
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != downRetryInterval {
				t.Errorf("requeue = %v, want %v", res.RequeueAfter, downRetryInterval)
			}
			got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
				t.Fatal(err)
			}
			c := got.Status.GetCondition(rtv1.TypeReady)
			if string(c.Reason) != "CredentialsNotExplicit" || c.Status != metav1.ConditionFalse {
				t.Errorf("Ready = %s/%s (%q), want False/CredentialsNotExplicit", c.Status, c.Reason, c.Message)
			}
			if !strings.Contains(c.Message, "sets "+userBody+";") {
				t.Errorf("message %q does not say `sets %s;`", c.Message, userBody)
			}
			if got.Status.ConnectionStatus != connDown {
				t.Errorf("connectionStatus = %q, want %q", got.Status.ConnectionStatus, connDown)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("the plugin ran (marker stat err = %v)", err)
			}
		})
	}
}
