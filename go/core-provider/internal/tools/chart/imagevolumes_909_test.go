package chart

import (
	"reflect"
	"strings"
	"testing"
)

// core-provider#909: an image volume (KEP-4639, spec.volumes[].image.reference) is pulled by the
// kubelet though it is in neither container list. krateo-scheduled-export 0.7.11 mounts jq that way.
// The fixtures are synthetic; the refs mirror the verified case.
const (
	curlRef = "quay.io/curl/curl:8.11.1@sha256:2db4e6a8fd6a0e4d0db5828b2722cf6db15c3005178a4c65588b903e4784ba11"
	jqRef   = "ghcr.io/jqlang/jq:1.8.1@sha256:4f34c6d23f4b1372ac789752cc955dc67c2ae177eb1b5860b75cdc5091ce6f91"
)

// curlAndJq is a pod spec with the curl container and the jq image volume.
const curlAndJq = "containers:\n- name: curl\n  image: " + curlRef + "\n" +
	"volumes:\n- name: jq\n  image:\n    reference: " + jqRef + "\n    pullPolicy: IfNotPresent\n" +
	"- name: scratch\n  emptyDir: {}\n- name: empty\n  image:\n    reference: \"\"\n"

// (b) CronJob: spec.jobTemplate.spec.template.spec.volumes, where the real case lives. Two CronJobs with
// the same two refs still give two images, jq first.
func TestExtractImages_ImageVolume_CronJob(t *testing.T) {
	one := workloadDoc("batch/v1", "CronJob", "cron", curlAndJq)
	want := []string{jqRef, curlRef}
	if got := refs(ExtractImages([]string{one})); !reflect.DeepEqual(got, want) {
		t.Errorf("refs = %v, want %v", got, want)
	}
	two := workloadDoc("batch/v1", "CronJob", "cron", curlAndJq)
	r := ExtractImages([]string{one, two})
	if got := refs(r); !reflect.DeepEqual(got, want) || r.Distinct != 2 {
		t.Errorf("two CronJobs with the same refs: refs = %v distinct = %d, want %v and 2", got, r.Distinct, want)
	}
}

// (a) Deployment-style: spec.template.spec.volumes, for every kind that has that shape.
func TestExtractImages_ImageVolume_TemplateSpecKinds(t *testing.T) {
	for _, k := range []struct{ apiVersion, kind, path string }{
		{"apps/v1", "Deployment", "tmpl"}, {"apps/v1", "StatefulSet", "tmpl"}, {"apps/v1", "DaemonSet", "tmpl"},
		{"apps/v1", "ReplicaSet", "tmpl"}, {"batch/v1", "Job", "tmpl"}, {"v1", "Pod", "pod"},
	} {
		t.Run(k.kind, func(t *testing.T) {
			// the container repeats the volume's ref: once in the result
			s := curlAndJq + "- name: dup\n  image:\n    reference: " + curlRef + "\n"
			if got, want := refs(ExtractImages([]string{workloadDoc(k.apiVersion, k.kind, k.path, s)})), []string{jqRef, curlRef}; !reflect.DeepEqual(got, want) {
				t.Errorf("refs = %v, want %v", got, want)
			}
		})
	}
}

func TestExtractImages_ImageVolumeLengthCheck(t *testing.T) {
	long := "reg/" + strings.Repeat("a", 600)
	r := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl",
		"containers:\n- name: c\n  image: reg/c:1\nvolumes:\n- name: v\n  image:\n    reference: "+long+"\n")})
	if r.Unknown == "" {
		t.Errorf("an over-long image volume reference was recorded: %v", refs(r))
	}
}
