package deploy

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

func shippedInspectorContainer(t *testing.T, overrides map[string]any) corev1.Container {
	t.Helper()
	var dep appsv1.Deployment
	m := renderShippedChart(t, overrides)["core-provider/templates/chart-inspector/deployment.yaml"]
	if err := yaml.Unmarshal([]byte(m), &dep); err != nil {
		t.Fatalf("decoding chart-inspector's Deployment: %v", err)
	}
	return controllerContainer(t, dep)
}

// #415: a TCP check passes a chart-inspector that can't answer; readiness asks /readyz on the port it
// serves on. Liveness stays TCP, so a busy inspector is not restarted for a slow answer.
func TestShippedInspectorDeployment_ReadinessAsksReadyz(t *testing.T) {
	c := shippedInspectorContainer(t, nil)
	p := c.ReadinessProbe
	if p == nil || p.HTTPGet == nil || p.TCPSocket != nil {
		t.Fatalf("readiness probe = %+v, want httpGet only", p)
	}
	if p.HTTPGet.Path != "/readyz" || p.HTTPGet.Port != intstr.FromString("http") {
		t.Errorf("readiness asks %q on port %s, want /readyz on \"http\"", p.HTTPGet.Path, p.HTTPGet.Port.String())
	}
	if port, ok := containerPort(c, "http"); !ok || port != 8081 {
		t.Errorf("container port \"http\" = %d (%v), want 8081", port, ok)
	}
	if l := c.LivenessProbe; l == nil || l.TCPSocket == nil || l.HTTPGet != nil {
		t.Errorf("liveness probe = %+v, want tcpSocket only", l)
	}
}

// A values file that sets the earlier TCP probe must still give a Deployment the API accepts: one handler.
func TestShippedInspectorDeployment_UserProbeReplacesTheDefault(t *testing.T) {
	c := shippedInspectorContainer(t, map[string]any{"chartInspector": map[string]any{
		"readinessProbe": map[string]any{"tcpSocket": map[string]any{"port": 8081}},
	}})
	if p := c.ReadinessProbe; p == nil || p.TCPSocket == nil || p.HTTPGet != nil {
		t.Errorf("readiness probe = %+v, want the user's tcpSocket alone", p)
	}
}
